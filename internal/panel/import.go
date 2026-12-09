// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yreidev/workbuddy2api-panel/internal/auth"
	"github.com/yreidev/workbuddy2api-panel/internal/pool"
	"github.com/yreidev/workbuddy2api-panel/internal/providers"
	"github.com/yreidev/workbuddy2api-panel/internal/proxies"
	"github.com/yreidev/workbuddy2api-panel/internal/targets"
)

// cockpitAccount 映射 cockpit tools 导出格式的单个账号。
type cockpitAccount struct {
	ID             string `json:"id"`
	Email          string `json:"email"`
	UID            string `json:"uid"`
	Nickname       string `json:"nickname"`
	AccessToken    string `json:"access_token"`
	RefreshToken   string `json:"refresh_token"`
	TokenType      string `json:"token_type"`
	ExpiresAt      int64  `json:"expires_at"`
	Domain         string `json:"domain"`
	Realm          string `json:"realm"`
	DosageNotify   string `json:"dosage_notify_code"`
	PaymentType    string `json:"payment_type"`
	Status         string `json:"status"`
	UsageUpdatedAt int64  `json:"usage_updated_at"`
	LastCheckin    int64  `json:"last_checkin_time"`
	CheckinStreak  int    `json:"checkin_streak"`
	CreatedAt      int64  `json:"created_at"`
	LastUsed       int64  `json:"last_used"`
}

// providersItem providers（新增平台）账号的一项：Manager.Import 的入参，原样透传。
type providersItem = providers.AccountInput

// importItem 导入文件里的一项，按来源格式分流：WorkBuddy 号池凭证，或 providers 平台账号。
type importItem struct {
	source    string // "gateway" / "cockpit" / "providers"
	acc       *auth.Auth
	providers *providersItem

	// providers 专用（校验与验证阶段使用）。
	providersManager *providers.Manager
	providerID       string // Import 成功后的 platform account_id
	providerTarget   string
}

// providersManager 在当前项上设置平台账号管理器（nil 时不支持 providers 格式）。
func (it *importItem) setProviders(m *providers.Manager) { it.providersManager = m }

// importAccounts 导入账号凭证，两种格式逐项自动识别：
//   - 网关自己的凭证（auth 文件的嵌套形 / 扁平形，即面板「导出凭证」得到的文件）：
//     企业 ID、域、设备 token 原样保留；
//   - cockpit tools 导出的账号（snake_case 字段）：没有企业 ID / 域，域按 domain 推断；
//   - providers 平台账号（扁平带 account_id + targets + credential，见 Manager.Export）：
//     连同 platform account_id、targets、分组、优先级一起恢复。
//
// 文件可以是单个对象（单个导出的 workbuddy-<uid>.json）、数组（批量导出 / cockpit），或
// 导出接口 / 迁移包的 {"accounts":[...]} 形状。
//
//	POST /panel/api/import（旧路径 /panel/api/import/cockpit 保留，同一个处理）
//	Content-Type: multipart/form-data
//	Body: file=<json>, proxy_pool=<池 ID>（可省：空 = 新号进这个域的默认池，"-" = 新号不绑），
//	      verify=<0|1>（可省，缺省 1：落盘后验证一次，见 import_verify.go）
//
// 代理：凭证里带 proxy_url 的认出（或新建）那个代理单独指定；选了池的号都放进那个池；原来就在号池里、
// 凭证里又没带代理的号沿用原来的绑定。
//
// 返回 {ok, total, imported, skipped, enabled, disabled, unknown, verification_skipped, errors, notes}。
// 其中 enabled/disabled/unknown 只在验证开启时有意义：enabled=可用（已在池中），
// disabled=凭证被上游拒绝已禁用（需重新登录），unknown=未能确认（留在池中等下一次使用发现）。
func (p *Panel) importAccounts(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "parse form: "+err.Error())
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "missing file field: "+err.Error())
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(file)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read file: "+err.Error())
		return
	}

	items, err := splitImportItems(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if len(items) == 0 {
		writeErr(w, http.StatusBadRequest, "empty accounts array")
		return
	}
	// 目标网关的 auths 目录可能还不存在（新机器首次导入）：先建好，否则逐项写盘失败，
	// 用户只看到一串「no such file or directory」而不知道是目录问题。同 loginPoll 的做法。
	if err := os.MkdirAll(p.cfg.AuthDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "创建凭证目录失败："+p.cfg.AuthDir+"："+err.Error())
		return
	}

	pool := strings.TrimSpace(r.FormValue("proxy_pool"))
	if p.cfg.Proxies != nil && pool != "" && pool != proxies.NoPool && p.cfg.Proxies.PoolByName(pool) != pool {
		writeErr(w, http.StatusNotFound, "代理池不存在："+pool)
		return
	}
	verify := r.FormValue("verify") != "0"

	var imported, skipped, enabled, disabled, unknown int
	var errs, notes []string

	for i, item := range items {
		it, msg := p.parseImportItem(item)
		if it == nil {
			skipped++
			errs = append(errs, fmt.Sprintf("#%d: %s", i+1, msg))
			continue
		}
		ok, msg := p.persistImported(it, pool)
		if !ok {
			skipped++
			errs = append(errs, fmt.Sprintf("#%d: %s", i+1, msg))
			continue
		}
		imported++

		if !verify {
			continue
		}
		res := p.verifyImported(it)
		if res.note != "" {
			notes = append(notes, res.note)
		}
		switch res.verdict {
		case importReady:
			enabled++
			p.settleImported(it, &notes)
		case importUnusable:
			disabled++
			p.dropImported(it, res.reason)
		default:
			unknown++
			// 未知不是「可以服务」：留在池里但暂停选号，下一次真实使用再判定。
			p.pauseImported(it)
		}
	}

	total := len(items)
	log.Printf("panel: import finished total=%d imported=%d skipped=%d enabled=%d disabled=%d unknown=%d",
		total, imported, skipped, enabled, disabled, unknown)
	out := map[string]any{
		"ok":       true,
		"total":    total,
		"imported": imported,
		"skipped":  skipped,
		"errors":   errs,
		"notes":    notes,
	}
	if verify {
		out["enabled"] = enabled
		out["disabled"] = disabled
		out["unknown"] = unknown
	} else {
		out["verification_skipped"] = true
	}
	writeJSON(w, http.StatusOK, out)
}

// persistImported 把一项落盘并登记：WorkBuddy 号写 auths/ 并入池；providers 账号走
// Manager.Import（它自己做合并与刷新）。返回成功与否 + 失败原因。
func (p *Panel) persistImported(it *importItem, pool string) (bool, string) {
	if it.source == "providers" {
		return p.persistProvider(it)
	}
	a := it.acc
	if p.cfg.Proxies != nil && a.ProxyBinding().Empty() {
		a.SetProxyBinding(p.cfg.Proxies.Binding(a.UID)) // 凭证里没带绑定：已有号沿用原来的
	}
	if err := a.SaveAtomic(); err != nil {
		return false, fmt.Sprintf("uid=%s: save auth failed: %v", a.UID, err)
	}
	p.cfg.Pool.Add(a)
	p.cfg.Pool.Revive(a.UID)
	if p.cfg.Proxies != nil {
		p.cfg.Proxies.TrackInto(a, pool)
	}
	return true, ""
}

// persistProvider providers 账号导入：优先使用凭证自带的平台账号 ID 以保住既有分组/优先级合并。
func (p *Panel) persistProvider(it *importItem) (bool, string) {
	if p.cfg.Providers == nil {
		return false, "平台账号管理未启用"
	}
	in := *it.providers
	if in.Target == "" || !targets.Valid(in.Target) || targets.WorkBuddy(in.Target) {
		return false, fmt.Sprintf("providers 账号 target 无效：%q", in.Target)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	id, err := p.cfg.Providers.Import(ctx, in)
	if err != nil {
		return false, fmt.Sprintf("providers 导入失败（target=%s name=%s）：%v", in.Target, in.Name, err)
	}
	it.providerID = id
	it.providerTarget = in.Target
	if it.acc == nil {
		it.acc = &auth.Auth{Nickname: in.Name, UID: id}
	}
	return true, ""
}

// pauseImported 验证未能确认的号：留在池里但暂停选号。错误处理链路没有「暂停」入口，
// 用一段很短的冷却等价实现（不写禁用原因，是冷却不是禁用），下一次真实使用若成功会自然恢复。
func (p *Panel) pauseImported(it *importItem) {
	if it.acc == nil || it.source == "providers" {
		return
	}
	p.cfg.Pool.Cooldown(it.acc.UID, pool.CoolSoft, importUnknownCooldown, "import verify: unverified")
}

// dropImported 撤销或禁用一次「已确认不可用」的导入。
//   - WorkBuddy 号：留在号池但禁用（面板里能看到「为什么不能用」，可手动重新登录复活）；
//   - providers 账号：移出平台账号（Import 会合并同身份，保留坏凭证只会挡住下次重新登录）。
func (p *Panel) dropImported(it *importItem, reason string) {
	if it.source == "providers" {
		if p.cfg.Providers != nil && it.providerID != "" {
			if err := p.cfg.Providers.Update(it.providerID, providers.AccountInput{}, true); err != nil {
				log.Printf("panel: 撤销 providers 导入 %s 失败：%v", shortUID(it.providerID), err)
			}
		}
		return
	}
	if it.acc == nil {
		return
	}
	if strings.TrimSpace(reason) == "" {
		reason = "import verify failed"
	}
	p.cfg.Pool.Disable(it.acc.UID, reason)
}

// parseImportItem 按格式识别一项并解析成待落盘对象；失败返回 nil + 原因。
func (p *Panel) parseImportItem(item json.RawMessage) (*importItem, string) {
	switch {
	case isGatewayAuth(item):
		a, msg := p.gatewayImportAuth(item)
		if a == nil {
			return nil, msg
		}
		return &importItem{source: "gateway", acc: a}, ""
	case isProvidersAuth(item):
		in, msg := parseProvidersItem(item)
		if in == nil {
			return nil, msg
		}
		it := &importItem{source: "providers", providers: in, providerTarget: in.Target}
		it.setProviders(p.cfg.Providers)
		return it, ""
	default:
		a, msg := p.cockpitImportAuth(item)
		if a == nil {
			return nil, msg
		}
		return &importItem{source: "cockpit", acc: a}, ""
	}
}

// isProvidersAuth 报告一项是不是 providers 平台账号（带 account_id + targets，或 credential 对象）。
// 先于 cockpit 判定：cockpit 用平铺的 access_token，providers 凭证嵌在 credential 里，互不混淆。
func isProvidersAuth(item json.RawMessage) bool {
	var probe struct {
		AccountID  string          `json:"account_id"`
		Credential json.RawMessage `json:"credential"`
	}
	if json.Unmarshal(item, &probe) != nil {
		return false
	}
	return probe.AccountID != "" && probe.Credential != nil || len(probe.Credential) > 2
}

// parseProvidersItem 解析一项 providers 账号（形状同 Manager.Export 的输出）。
func parseProvidersItem(item json.RawMessage) (*providersItem, string) {
	var in providersItem
	if err := json.Unmarshal(item, &in); err != nil {
		return nil, "providers 格式解析失败：" + err.Error()
	}
	if in.Target == "" {
		return nil, "providers 账号缺少 target"
	}
	return &in, ""
}

// splitImportItems 把导入文件拆成逐项的 JSON：单个对象视为一项，数组逐元素。
// 带 "accounts" 数组的对象（导出接口与迁移包的形状）按数组展开。
func splitImportItems(raw []byte) ([]json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '{' {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil {
			return nil, err
		}
		// 单个凭证对象不会带 "accounts" 键，带就一定是导出包。
		if arr, ok := probe["accounts"]; ok {
			var items []json.RawMessage
			if err := json.Unmarshal(arr, &items); err != nil {
				return nil, err
			}
			return items, nil
		}
		return []json.RawMessage{raw}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// isGatewayAuth 报告一项是不是网关自己的凭证格式：嵌套形带 "auth"、扁平形带 "accessToken"
// （与 auth.Parse 的两种形态一致）。cockpit 用 snake_case 的 access_token，不会误判。
func isGatewayAuth(item json.RawMessage) bool {
	var probe map[string]json.RawMessage
	if json.Unmarshal(item, &probe) != nil {
		return false
	}
	_, nested := probe["auth"]
	_, flat := probe["accessToken"]
	return nested || flat
}

// gatewayImportAuth 解析网关格式的一项，返回待落盘的凭证；失败时 Auth 为 nil、附原因。
// 企业 ID / 域 / 设备 token 由 auth.Parse 原样带回；旧文件没存域时按 domain 补上。
func (p *Panel) gatewayImportAuth(item json.RawMessage) (*auth.Auth, string) {
	a, err := auth.Parse(item)
	if err != nil {
		return nil, err.Error()
	}
	a.UID = strings.TrimSpace(a.UID)
	if a.UID == "" || strings.TrimSpace(a.RefreshToken) == "" {
		return nil, fmt.Sprintf("missing required fields (uid=%s)", a.UID)
	}
	if !validImportUID(a.UID) {
		return nil, fmt.Sprintf("invalid uid (uid=%s)", a.UID)
	}
	a.FilePath = filepath.Join(p.cfg.AuthDir, fmt.Sprintf("workbuddy-%s.json", a.UID))
	_, _ = a.BackfillRealm()
	return a, ""
}

// cockpitImportAuth 把 cockpit tools 格式的一项转成待落盘的凭证；失败时 Auth 为 nil、附原因。
func (p *Panel) cockpitImportAuth(item json.RawMessage) (*auth.Auth, string) {
	var acc cockpitAccount
	if err := json.Unmarshal(item, &acc); err != nil {
		return nil, "invalid json: " + err.Error()
	}
	uid := strings.TrimSpace(acc.UID)
	at := strings.TrimSpace(acc.AccessToken)
	rt := strings.TrimSpace(acc.RefreshToken)
	if uid == "" || at == "" || rt == "" {
		return nil, fmt.Sprintf("missing required fields (id=%s)", acc.ID)
	}
	if !validImportUID(uid) {
		return nil, fmt.Sprintf("invalid uid (id=%s)", acc.ID)
	}

	// expires_at 兼容秒与毫秒；未提供（<=0）保持 0，让首次使用或保活刷新补回真实到期时间。
	expiresAt := auth.NormalizeExpiresAt(acc.ExpiresAt)

	nickname := acc.Nickname
	if strings.TrimSpace(nickname) == "" {
		nickname = acc.Email
	}

	a := &auth.Auth{
		AccessToken:  at,
		RefreshToken: rt,
		ExpiresAt:    expiresAt,
		Domain:       acc.Domain,
		UID:          uid,
		Nickname:     nickname,
		FilePath:     filepath.Join(p.cfg.AuthDir, fmt.Sprintf("workbuddy-%s.json", uid)),
	}

	explicitRealm := strings.ToLower(strings.TrimSpace(acc.Realm))
	if explicitRealm != "cn" && explicitRealm != "global" {
		explicitRealm = ""
	}
	realm := auth.ResolveRealm(explicitRealm, acc.Domain)
	if _, err := auth.BackfillRealmFor(a, realm); err != nil {
		return nil, fmt.Sprintf("uid=%s: set realm failed: %v", uid, err)
	}
	return a, ""
}

// validImportUID 校验导入 uid 是否可用于拼文件名（同 login.go validUID 口径）。
func validImportUID(uid string) bool {
	if uid == "" || len(uid) > 64 {
		return false
	}
	for _, c := range uid {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// shortUID 日志与备注里的 uid 短写（前 8 位）。
func shortUID(uid string) string {
	if len(uid) > 8 {
		return uid[:8]
	}
	return uid
}
