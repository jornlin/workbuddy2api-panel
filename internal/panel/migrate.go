// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

// migrate.go 凭证迁移：从源网关拉取凭证 → 逐个验证「能不能真的服务」→ 分拣 → (可选) 导入。
//
// 与 importAccounts（把一份文件写进当前网关）的区别：迁移面对的是另一台正在运行的网关，
// 目标是回答「源网关里哪些号的凭证还能用」，并只把能用的搬过来。
//
//	ready     可用   →（run=true 时）导入本机入池，并做使用类动作（签到等）
//	unusable  不可用 → 只写进报告，不导入：搬过来只会再撞一次同样的拒绝
//	unknown   未知   → 只写进报告，不导入：不凭猜测让可能是坏号的凭证接流量
//
// 验证发生在**临时 Auth** 上：不落盘、不进号池，刷新只改内存。只有 ready 的凭证在应用阶段
// 才真正写入本机 auths/。因此 run=false 时本次迁移对源网关与本机都只读。
//
//	POST /panel/api/accounts/migrate
//	Body: {"source_url":"http://10.0.1.36:7863","source_key":"...","all":true,
//	       "uids":[...]（可选，与 all 取并集）,"verify":true（缺省）,"run":false,
//	       "proxy_pool":"池名 | none"}
//
// 返回迁移报告（JSON），可直接存档作为「哪些号、为什么、能不能用」的凭证清单。
package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/yreidev/workbuddy2api-panel/internal/auth"
	"github.com/yreidev/workbuddy2api-panel/internal/upstream"
)

const (
	migrateHTTPTimeout  = 60 * time.Second // 单次源网关调用上限
	migrateTotalTimeout = 30 * time.Minute // 整次迁移上限（按号串行验证，大池也够）
	migrateReportVer    = 1
	migrateNoPool       = "none" // proxy_pool=none：导入的号不绑代理
)

// migrateRequest 迁移请求体。
type migrateRequest struct {
	SourceURL string   `json:"source_url"`
	SourceKey string   `json:"source_key"`
	UIDs      []string `json:"uids"`
	All       bool     `json:"all"`
	Verify    *bool    `json:"verify"`
	Run       bool     `json:"run"`
	ProxyPool string   `json:"proxy_pool"`
}

// migrateItem 报告里的单个账号。
type migrateItem struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname"`
	Realm    string `json:"realm,omitempty"`
	Export   string `json:"export"`           // 导出渠道：workbuddy / providers / cockpit
	Verdict  string `json:"verdict"`          // ready / unusable / unknown
	Reason   string `json:"reason,omitempty"` // 非 ready 的原因
	Detail   string `json:"detail,omitempty"` // ready 的补充（如「令牌已刷新」）
	doc      map[string]any
}

// migrateReport 迁移报告。
type migrateReport struct {
	Version     int            `json:"version"`
	GeneratedAt time.Time      `json:"generated_at"`
	Source      string         `json:"source"`
	Verified    bool           `json:"verified"`
	Total       int            `json:"total"`
	Ready       []migrateItem  `json:"ready"`
	Unusable    []migrateItem  `json:"unusable"`
	Unknown     []migrateItem  `json:"unknown"`
	Applied     map[string]any `json:"applied,omitempty"`
}

// accountsMigrate 迁移入口。
func (p *Panel) accountsMigrate(w http.ResponseWriter, r *http.Request) {
	var req migrateRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式错误："+err.Error())
		return
	}
	base, err := migrateBase(req.SourceURL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "source_url 无效："+err.Error())
		return
	}
	key := strings.TrimSpace(req.SourceKey)
	if key == "" {
		writeErr(w, http.StatusBadRequest, "source_key 不能为空（源网关的管理员 api_key）")
		return
	}
	if key == p.loadAdminKey() {
		writeErr(w, http.StatusBadRequest, "source_url 不能指向当前网关")
		return
	}
	if !req.All && len(req.UIDs) == 0 {
		writeErr(w, http.StatusBadRequest, "需要给出 uids，或 all=true")
		return
	}
	proxyPool := strings.TrimSpace(req.ProxyPool)
	if req.Run && p.cfg.Proxies != nil && proxyPool != "" && proxyPool != migrateNoPool && p.cfg.Proxies.PoolByName(proxyPool) != proxyPool {
		writeErr(w, http.StatusNotFound, "代理池不存在："+proxyPool)
		return
	}
	verify := true
	if req.Verify != nil {
		verify = *req.Verify
	}

	ctx, cancel := context.WithTimeout(r.Context(), migrateTotalTimeout)
	defer cancel()

	uids := req.UIDs
	docs, err := p.sourceExport(ctx, base, key)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "从源网关拉取凭证失败（源网关需为本版本，支持 all 导出）："+err.Error())
		return
	}
	if req.All {
		uids = nil
		for _, doc := range docs {
			uids = append(uids, docUID(doc))
		}
	} else {
		total, err := p.sourceCount(ctx, base, key)
		if err != nil {
			log.Printf("panel: 迁移源 %s 取 count 失败（不影响迁移）：%v", base, err)
		} else if total != len(docs) {
			log.Printf("panel: 迁移源 %s 导出 %d 个号，count 报 %d，按实际导出为准", base, len(docs), total)
		}
	}
	p.runMigration(w, r, req, base, verify, uids, docs)
}

// runMigration 按请求的 uids 过滤导出结果，验证、分拣，可选应用，然后写报告。
func (p *Panel) runMigration(w http.ResponseWriter, r *http.Request, req migrateRequest, base string, verify bool, uids []string, docs []map[string]any) {
	want := make(map[string]bool, len(uids))
	for _, uid := range uids {
		want[strings.TrimSpace(uid)] = true
	}
	selected := make([]map[string]any, 0, len(docs))
	for _, doc := range docs {
		if want[docUID(doc)] {
			selected = append(selected, doc)
		}
	}
	if len(selected) == 0 {
		writeErr(w, http.StatusNotFound, "源网关里没有这些 uid")
		return
	}
	sort.SliceStable(selected, func(i, j int) bool { return docUID(selected[i]) < docUID(selected[j]) })

	rep := migrateReport{Version: migrateReportVer, GeneratedAt: time.Now(), Source: base, Verified: verify}
	rep.Ready, rep.Unusable, rep.Unknown = []migrateItem{}, []migrateItem{}, []migrateItem{}
	for _, doc := range selected {
		item := p.inspectMigrationDoc(doc, verify)
		rep.Total++
		switch item.Verdict {
		case "ready":
			rep.Ready = append(rep.Ready, item)
		case "unusable":
			rep.Unusable = append(rep.Unusable, item)
		default:
			rep.Unknown = append(rep.Unknown, item)
		}
	}
	if req.Run {
		rep.Applied = p.applyMigration(rep.Ready, strings.TrimSpace(req.ProxyPool))
	}
	log.Printf("panel: 迁移源 %s total=%d ready=%d unusable=%d unknown=%d run=%v verify=%v",
		base, rep.Total, len(rep.Ready), len(rep.Unusable), len(rep.Unknown), req.Run, verify)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, rep)
}

// migrateBase 校验并规整源网关地址（只接受 http/https，去掉尾部斜杠）。
func migrateBase(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("只支持 http/https")
	}
	if u.Host == "" {
		return "", fmt.Errorf("缺少主机")
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/"), nil
}

// loadAdminKey 当前网关管理员密钥（面板鉴权用的就是它；空表示未开启鉴权）。
func (p *Panel) loadAdminKey() string {
	if p.cfg.Live != nil {
		return p.cfg.Live.Load().APIKey
	}
	return p.cfg.APIKey
}

// sourceCall 调一次源网关面板接口。
func sourceCall(ctx context.Context, base, key, method, path string, body []byte) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := &http.Client{Timeout: migrateHTTPTimeout}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s %s: HTTP %d %s", method, path, resp.StatusCode, truncateString(string(raw), 160))
	}
	return raw, nil
}

// sourceCount 源网关能导出的号数（GET /panel/api/accounts/export/count）。
func (p *Panel) sourceCount(ctx context.Context, base, key string) (int, error) {
	raw, err := sourceCall(ctx, base, key, http.MethodGet, "/panel/api/accounts/export/count", nil)
	if err != nil {
		return 0, err
	}
	var c struct {
		Total int `json:"total"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return 0, err
	}
	return c.Total, nil
}

// sourceExport 源网关全量导出（POST /panel/api/accounts/export {"all":true}）。
func (p *Panel) sourceExport(ctx context.Context, base, key string) ([]map[string]any, error) {
	raw, err := sourceCall(ctx, base, key, http.MethodPost, "/panel/api/accounts/export", []byte(`{"all":true}`))
	if err != nil {
		return nil, err
	}
	var wrap struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, fmt.Errorf("解析导出结果：%w", err)
	}
	return wrap.Accounts, nil
}

// inspectMigrationDoc 在**临时 Auth**（无 FilePath）上验证一份源网关凭证。
// 验证期间的刷新只改内存，本机 auths 不受影响；doc 保留在 item 里供应用阶段使用。
func (p *Panel) inspectMigrationDoc(doc map[string]any, verify bool) migrateItem {
	item := migrateItem{UID: docUID(doc), doc: doc, Export: exportChannel(doc)}
	if !verify {
		item.Verdict = "ready"
		return item
	}
	raw, _ := json.Marshal(doc)
	a, err := auth.Parse(raw)
	if err != nil {
		item.Verdict, item.Reason = "unusable", "凭证格式无效："+shortMsg(err)
		return item
	}
	item.Nickname, item.Realm = a.Nickname, a.Realm()
	res := p.probeDetached(a)
	item.Verdict, item.Reason, item.Detail = verdictString(res.verdict), res.reason, res.note
	return item
}

// probeDetached 对不在号池、没有 FilePath 的临时 Auth 判可用性。判定口径与导入验证一致：
// 余额正常即可用；401 → 刷新后重试；刷新被拒 → 不可用；网络类 → 未知。
func (p *Panel) probeDetached(a *auth.Auth) importResult {
	label := fmt.Sprintf("%s(%s)", a.Nickname, shortUID(a.UID))
	if !a.NeedsRefresh(importAheadThreshold) {
		if _, _, err := p.cfg.Upstream.UserResource(a); err == nil {
			return importResult{verdict: importReady}
		} else if !isUnauthorized(err) && !upstream.IsRefreshableError(err) {
			return classifyProbeError(label, err)
		}
	}
	if err := p.cfg.Upstream.RefreshToken(a); err != nil {
		if isUnauthorized(err) || isSessionDead(err) {
			return importResult{verdict: importUnusable, reason: "刷新令牌被上游拒绝（" + shortMsg(err) + "），需重新登录"}
		}
		return classifyProbeError(label, err)
	}
	if _, _, err := p.cfg.Upstream.UserResource(a); err != nil && isUnauthorized(err) {
		return importResult{verdict: importUnusable, reason: "刷新成功后余额接口仍返回 401（" + shortMsg(err) + "）"}
	}
	return importResult{verdict: importReady, note: "令牌已刷新"}
}

// applyMigration 把 ready 的凭证写进本机：落盘 → 入池 → 再次验证 → 使用类动作。
func (p *Panel) applyMigration(ready []migrateItem, proxyPool string) map[string]any {
	var imported, enabled, disabled, failed int
	var errs []string
	for _, item := range ready {
		raw, _ := json.Marshal(item.doc)
		it, msg := p.parseImportItem(raw)
		if it == nil {
			failed++
			errs = append(errs, item.UID+": "+msg)
			continue
		}
		ok, msg := p.persistImported(it, proxyPool)
		if !ok {
			failed++
			errs = append(errs, item.UID+": "+msg)
			continue
		}
		imported++
		res := p.verifyImported(it)
		switch res.verdict {
		case importReady:
			enabled++
			p.settleImported(it, &errs)
		case importUnusable:
			disabled++
			p.dropImported(it, res.reason)
		}
	}
	return map[string]any{
		"imported": imported,
		"enabled":  enabled,
		"disabled": disabled,
		"failed":   failed,
		"errors":   errs,
	}
}

// verdictString 内部结论 → 报告字符串。
func verdictString(v importVerdict) string {
	switch v {
	case importReady:
		return "ready"
	case importUnusable:
		return "unusable"
	default:
		return "unknown"
	}
}

// docUID 凭证文档里的 uid：嵌套形 account.uid、扁平形 uid。
func docUID(doc map[string]any) string {
	if acc, ok := doc["account"].(map[string]any); ok {
		if uid, _ := acc["uid"].(string); uid != "" {
			return uid
		}
	}
	uid, _ := doc["uid"].(string)
	return uid
}

// exportChannel 报告里标注这份凭证的来路，便于按渠道分桶统计。
func exportChannel(doc map[string]any) string {
	if _, ok := doc["credential"]; ok {
		return "providers"
	}
	if _, ok := doc["auth"]; ok {
		return "workbuddy"
	}
	return "cockpit"
}

// truncateString 截断字符串（按字节，用于错误正文摘要）。
func truncateString(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
