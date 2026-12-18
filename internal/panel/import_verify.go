// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

// import_verify.go 导入后「凭证能不能用」的验证。
//
// 迁移到新网关最常见的期望是「导进去就能用」。落盘只说明令牌写进了 auths/，不代表能用：
// 访问令牌可能早已过期、刷新令牌可能已被上游吊销（invalid_grant / 12153 revoked）、
// 设备 token 可能失效。旧导入流程对这些一概不知，只能等真实请求逐个撞上；坏号留在池里
// 还会让之后每个请求在它身上白白轮转一次，并把它推成熔断。
//
// 判定只看「上游是否给出正常回应」，三态：
//
//	ready     可用：余额接口（或 providers 测活）返回正常——令牌有效，或刷新成功
//	unusable  不可用：刷新被拒 / 刷新后仍 401 / 缺刷新令牌且访问令牌已过期 → 当场禁用
//	unknown   未知：网络错误、超时、上游 5xx、代理不通 → 不禁用，交给下一次使用发现
//
// 只有 ready 的号才做使用类动作（签到 / 注册激活 / 领试用）——对确定不可用的号做这些
// 只是多一轮无意义的失败。
package panel

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/yreidev/workbuddy2api-panel/internal/providers"
	"github.com/yreidev/workbuddy2api-panel/internal/targets"
	"github.com/yreidev/workbuddy2api-panel/internal/upstream"
)

// importVerdict 单个导入项的验证结论。
type importVerdict int

const (
	importReady importVerdict = iota
	importUnusable
	importUnknown
)

// importProbeTimeout 单个号验证的硬上限。余额接口自身没有 ctx 取消（靠 HTTP.Timeout 兜底），
// 用 ctx 在这里封顶，避免一个慢号拖住整批导入。探测跑在独立 goroutine 里，到点即放弃结果，
// 不会阻塞后续项。
const importProbeTimeout = 30 * time.Second

// importAheadThreshold 导入时剩余有效期不足这么久就当作过期，先刷新再验证。比运行时预留
// 刷新窗口（10m）略大：刚导入的号马上就可能接到请求。
const importAheadThreshold = 10 * time.Minute

// importUnknownCooldown 验证未能确认的号（网络错误 / 上游 5xx / 代理暂时不通）暂停选号的时长。
// 短冷却期间它留作事后复核（面板里能看到），等它自然过期后再交给真实请求判定。
const importUnknownCooldown = 2 * time.Minute

// importResult 单个导入项的验证结果。
type importResult struct {
	verdict importVerdict
	note    string // 给人看的补充说明（进 notes / 日志）
	reason  string // 不可用时写进号的禁用原因
}

// verifyImported 验证一个已登记进号池（WorkBuddy）或已导入（providers）的凭证。
func (p *Panel) verifyImported(it *importItem) importResult {
	if it.source == "providers" {
		return p.verifyProvider(it)
	}
	return p.probeWithinTimeout(it)
}

// probeWithinTimeout 跑一次 WorkBuddy 号验证，超过 importProbeTimeout 放弃结果（归未知）。
func (p *Panel) probeWithinTimeout(it *importItem) importResult {
	label := fmt.Sprintf("%s(%s)", it.acc.Nickname, shortUID(it.acc.UID))
	done := make(chan importResult, 1)
	go func() { done <- p.probeWorkBuddy(it) }()
	select {
	case r := <-done:
		return r
	case <-time.After(importProbeTimeout):
		return importResult{verdict: importUnknown, note: label + ": 验证超时，未禁用"}
	}
}

// probeWorkBuddy WorkBuddy 号验证：
//  1. 有效期足够 → 直接查余额；401 / 可刷新错误 → 走第 2 步；
//  2. 显式刷新令牌（RefreshToken 会采纳磁盘上可能被别处刷新过的新值）。刷新成功即证明
//     凭证有效：新令牌写回后返回可用，余额查不到只记补充说明；
//  3. 刷新被拒（12153 / invalid_grant 等）→ 不可用。
func (p *Panel) probeWorkBuddy(it *importItem) importResult {
	a := it.acc
	label := fmt.Sprintf("%s(%s)", a.Nickname, shortUID(a.UID))
	// 代理门禁：启用代理池后，出不了站的号先别去上游——请求会在门禁处被拦下，
	// 此时的上游错误与凭证无关，不能据此判「不可用」。交给下一次真正能出站时再判定。
	if p.cfg.Proxies != nil && p.cfg.Proxies.Enabled() {
		if reason := p.cfg.Proxies.Blocked(a.UID); reason != "" {
			return importResult{verdict: importUnknown, note: label + ": 代理暂不可用（" + reason + "），未验证"}
		}
	}
	if !a.NeedsRefresh(importAheadThreshold) {
		remain, total, err := p.cfg.Upstream.UserResource(a)
		if err == nil {
			p.cfg.Pool.ReenableIfCredits(a.UID, remain, total)
			return importResult{verdict: importReady}
		}
		if !isUnauthorized(err) && !upstream.IsRefreshableError(err) {
			// 5xx / 403 等不是「凭证被拒」，也刷新不了：归未知，别误禁用。
			return classifyProbeError(label, err)
		}
	}
	if err := p.cfg.Upstream.RefreshToken(a); err != nil {
		if isUnauthorized(err) || isSessionDead(err) {
			return importResult{
				verdict: importUnusable,
				reason:  "import verify: refresh token rejected; re-login required",
				note:    label + ": 刷新令牌被上游拒绝（" + shortMsg(err) + "），已禁用等重新登录",
			}
		}
		return classifyProbeError(label, err)
	}
	// 刷新成功：新令牌必须写回，否则网关重启后又拿旧凭证去换（旧刷新令牌多半已被吊销）。
	if err := a.SaveAtomic(); err != nil {
		log.Printf("panel: 导入验证 %s 刷新后保存失败：%v", label, err)
	}
	detail := "令牌已刷新"
	if remain, total, err := p.cfg.Upstream.UserResource(a); err == nil {
		p.cfg.Pool.ReenableIfCredits(a.UID, remain, total)
	} else {
		detail += "，余额查询失败（" + shortMsg(err) + "）"
	}
	return importResult{verdict: importReady, note: label + ": " + detail}
}

// verifyProvider providers 账号：File 已由 Manager.Import 落盘，这里只做在线测活。
// 不通过且属于凭证被拒时返回不可用，由调用方撤销这次导入。
func (p *Panel) verifyProvider(it *importItem) importResult {
	label := fmt.Sprintf("%s(%s)", it.acc.Nickname, shortUID(it.providerID))
	if p.cfg.ProviderLiveness == nil {
		return importResult{verdict: importUnknown, note: label + ": 平台测活未启用，未验证"}
	}
	model := firstModelForTarget(p.cfg.Providers, it.providerTarget)
	if model == "" {
		return importResult{verdict: importUnknown, note: label + ": 没有可用测活模型，未验证"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), importProbeTimeout)
	defer cancel()
	if _, err := p.cfg.ProviderLiveness(ctx, it.providerID, model); err != nil {
		if isCredentialError(err) {
			return importResult{
				verdict: importUnusable,
				reason:  "import verify: provider credential rejected",
				note:    label + ": 平台凭证被拒绝（" + shortMsg(err) + "），已撤销导入",
			}
		}
		return importResult{verdict: importUnknown, note: label + ": 测活未通过（" + shortMsg(err) + "），未撤销"}
	}
	return importResult{verdict: importReady}
}

// settleImported 对「可用」的号做使用类动作（签到 / 激活 / 领试用），失败只记日志。
//   - providers 账号不签到；
//   - 绑了「不可用」代理的号先不签到（出站本来就不通，签到只会撞代理门禁）；
//   - 「只许走代理」打开且这个号没绑代理：登记一组代表性使用类动作（按域）并说明原因，
//     不再调用——调用本身会被同一个门禁拦下。无代理池时（开发/测试）照常调用。
//
// 暂停时长是一个很短的冷却：号仍在池里（面板可见、事后可复核），冷却到期后再交给真实请求判定。
func (p *Panel) settleImported(it *importItem, notes *[]string) {
	if it.acc == nil || it.source == "providers" {
		return
	}
	a := it.acc
	label := fmt.Sprintf("%s(%s)", a.Nickname, shortUID(a.UID))
	var actions []string
	if a.IsGlobal() {
		actions = []string{"注册激活", "领试用"}
	} else if !a.IsEnterprise() {
		actions = []string{"签到"}
	}
	// 代理池没启用（没有池、也没开「只许走代理」）时直连，不问门禁——同 Registry.Enabled 口径；
	// 启用了才检查「这个号是否被门禁挡住」（代理不可用 / 只许走代理但没绑）。
	if p.cfg.Proxies != nil && p.cfg.Proxies.Enabled() {
		if reason := p.cfg.Proxies.Blocked(a.UID); reason != "" {
			*notes = append(*notes, fmt.Sprintf("%s: 先不%s，%s", label, joinActions(actions), reason))
			return
		}
		if p.cfg.Proxies.Settings().RequireBound && a.ProxyBinding().Empty() {
			*notes = append(*notes, fmt.Sprintf("%s: 先不%s，没绑代理（只许走号的代理已打开）", label, joinActions(actions)))
			return
		}
	}
	if a.IsGlobal() {
		if activated, err := p.cfg.Upstream.GlobalCompleteRegistration(a); err != nil {
			log.Printf("panel: import global 注册激活 %s: %v", label, err)
		} else if activated {
			log.Printf("panel: import global 注册激活 %s 完成", label)
		}
		if claimed, err := p.cfg.Upstream.ClaimTrial(a); err != nil {
			log.Printf("panel: import global trial %s: %v", label, err)
		} else if claimed {
			log.Printf("panel: import global trial %s 已领", label)
		}
	}
	if a.IsEnterprise() {
		// 企业版签到会被上游 400 拒绝（同 loginPoll）；余额照查。
	} else {
		// 签到成功与上游「今天已签到」幂等拒绝均标记当日已签（对齐上游导入行为）。
		if err := p.cfg.Upstream.DailyCheckin(a); err != nil {
			if upstream.IsAlreadyCheckin(err) {
				p.cfg.Pool.NoteCheckinDone(a.UID)
			} else {
				log.Printf("panel: import checkin %s: %v", label, err)
			}
		} else {
			p.cfg.Pool.NoteCheckinDone(a.UID)
		}
	}
	// 到期积分明细同步（对齐上游导入：用带到期时间的明细接口，面板能展示到期分布）。
	if rm, tt, expiring, earliestAt, earliestRemaining, err := p.cfg.Upstream.UserResourceDetailedWithExpiry(a, p.expiringSoonWindow()); err == nil {
		p.cfg.Pool.ReenableIfCredits(a.UID, rm, tt)
		p.cfg.Pool.SetCreditsDetailed(a.UID, rm, tt, expiring, earliestAt, earliestRemaining)
	}
}

// joinActions 把使用类动作拼成一句（空列表给「使用类操作」）。
func joinActions(actions []string) string {
	switch len(actions) {
	case 0:
		return "使用类操作"
	case 1:
		return actions[0]
	default:
		return strings.Join(actions, " / ")
	}
}

// classifyProbeError 网络类错误归未知（不禁用），其余归不可用。
func classifyProbeError(label string, err error) importResult {
	if isTransportError(err) {
		return importResult{verdict: importUnknown, note: label + ": 网络错误，未禁用（" + shortMsg(err) + "）"}
	}
	return importResult{
		verdict: importUnusable,
		reason:  "import verify failed: " + shortMsg(err),
		note:    label + ": 验证失败（" + shortMsg(err) + "），已禁用",
	}
}

// 三个错误分类判定做成变量：测试可在进程内替换，无网模拟 401 / 12153 / 网络错误。
var (
	// isUnauthorized 错误是否为 401（令牌失效，可能刷新恢复）。
	isUnauthorized = func(err error) bool {
		var ue *upstream.Error
		return errors.As(err, &ue) && ue.Status == 401
	}
	// isSessionDead 错误是否为 12153 session dead（刷新令牌被吊销）。
	isSessionDead = func(err error) bool {
		var ue *upstream.Error
		return errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead
	}
	// isTransportError 错误是否为「没拿到上游回应」（超时、连接失败）。带 HTTP 状态码的错误
	// （含 5xx）都不算——说明连接是通的，上游确实拒绝或出错了。
	isTransportError = func(err error) bool {
		var ue *upstream.Error
		return !errors.As(err, &ue)
	}
	// isCredentialError providers 测活失败是否属于凭证被拒（而非网络/额度问题）。
	isCredentialError = func(err error) bool {
		msg := strings.ToLower(err.Error())
		for _, m := range []string{
			"401", "unauthorized", "invalid_grant", "invalid_token", "token expired", "token revoked",
			"重新授权", "凭证失效", "登录过期", "需要重新",
		} {
			if strings.Contains(msg, m) {
				return true
			}
		}
		return false
	}
)

// shortMsg 错误消息压成一行。
func shortMsg(err error) string {
	if err == nil {
		return ""
	}
	s := strings.ReplaceAll(err.Error(), "\n", " ")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

// firstModelForTarget 从平台账号视图里取该目标下的一个模型（优先测活模型），拼成对外模型名。
func firstModelForTarget(m *providers.Manager, target string) string {
	if m == nil || target == "" {
		return ""
	}
	for _, a := range m.List() {
		for _, t := range a.Targets {
			if t != target {
				continue
			}
			if a.LivenessModel != "" {
				return a.LivenessModel
			}
			for _, model := range a.Models {
				if model.ID != "" {
					return targets.Public(target, model.ID)
				}
			}
		}
	}
	return ""
}
