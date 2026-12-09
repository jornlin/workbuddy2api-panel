// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

package panel

// import_verify_test.go 导入验证的三态语义：可用 / 不可用（禁用）/ 未知（不禁用），以及
// 「只有可用的号才做签到等使用类动作」。上游一律走假 Transport，不连外网。

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// panelImport 发送一次导入请求，带 verify 参数。
func panelImport(t *testing.T, p *Panel, file []byte, verify string) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "accounts.json")
	_, _ = fw.Write(file)
	_ = mw.WriteField("verify", verify)
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/import", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

// importVerifyRefreshRT 是测试用的刷新端点行为：本机导入验证恒按「令牌已过期」处理，
// 所以每个导入用例都会经过刷新端点。不关心的用例统一回这个固定响应，避免在每条测试里
// 重复登记；需要验证刷新失败的用例自己覆盖。
type importVerifyRefreshRT struct {
	base http.RoundTripper
}

func (f importVerifyRefreshRT) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token/refresh") {
		body := `{"accessToken":"at-refreshed","refreshToken":"rt-refreshed","expiresIn":5184000}`
		if strings.HasSuffix(r.URL.Host, "workbuddy.ai") {
			// 国际版刷新走统一信封形响应（data 里才是令牌）。
			body = `{"data":{"accessToken":"at-refreshed","refreshToken":"rt-refreshed","expiresIn":5184000}}`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	return f.base.RoundTrip(r)
}

// withImportRefreshStubbing 给面板的上游加一层「刷新端点 + 登录取账号」应答。
// 导入验证会刷新令牌，刷新第二步要用新令牌取账号（与登录同一端点），各个导入用例都要答。
// 需要自定义取账号结果的用例可在调用后覆盖登记。
func withImportRefreshStubbing(t *testing.T, p *Panel, up *autoUpstream, uid, nick string) {
	t.Helper()
	withImportRefresh(t, p)
	// 国内版刷新第二步：GET /v2/plugin/account（data 就是账号）。
	up.on(http.MethodGet, autoChatHost, loginAccountPathCN, "",
		autoOK(autoEnvelope(`{"uid":"`+uid+`","nickname":"`+nick+`"}`)))
	// 国际版刷新第二步：GET /v2/plugin/accounts（data.accounts[]，非空才通过身份核对）。
	up.on(http.MethodGet, loginGlobalHost, "/v2/plugin/accounts", "",
		autoOK(autoEnvelope(`{"accounts":[{"uid":"`+uid+`","nickname":"`+nick+`","lastLogin":null}]}`)))
	// 国际版登录后还会再取一次账号列表，结果不影响登录（与 loginRouteAccount 同口径）。
	up.on(http.MethodGet, loginGlobalHost, loginAccountPathGlobal, "",
		autoOK(autoEnvelope(`{"uid":"`+uid+`","nickname":"`+nick+`"}`)))
}

// withImportRefresh 给面板的上游加一层刷新端点应答。
func withImportRefresh(t *testing.T, p *Panel) {
	t.Helper()
	p.cfg.Upstream.HTTP = &http.Client{Transport: importVerifyRefreshRT{base: p.cfg.Upstream.HTTP.Transport}}
}

// overrideProbe 临时替换验证用判定函数，测试结束还原。
func overrideProbe(t *testing.T, unauthorized, sessionDead, transport func(error) bool) {
	t.Helper()
	ou, os, ot := isUnauthorized, isSessionDead, isTransportError
	if unauthorized != nil {
		isUnauthorized = unauthorized
	}
	if sessionDead != nil {
		isSessionDead = sessionDead
	}
	if transport != nil {
		isTransportError = transport
	}
	t.Cleanup(func() { isUnauthorized, isSessionDead, isTransportError = ou, os, ot })
}

// gwItem 构造网关格式的一个导入项；expiresAt 传未来秒数即「有效期内」、传 1 即「已过期」。
const gwItem = `{"auth":{"accessToken":"at-v","refreshToken":"rt-v","expiresAt":9999999999,"domain":"www.codebuddy.cn"},` +
	`"account":{"uid":"u-verify","nickname":"验证号"}}`

// 验证通过：余额正常 → enabled，且做签到（使用类动作）。
func TestImportVerifyReadySettles(t *testing.T) {
	p, up, dir := newLoginPanel(t)
	withImportRefresh(t, p)
	up.on(http.MethodPost, autoBillingHost, checkinPathCN, "", autoOK(autoEnvelope("{}")))
	up.on(http.MethodPost, autoBillingHost, resourcePathCN, "", autoOK(loginResourceBody(88, 100)))
	out := panelImport(t, p, []byte(`{"accounts":[`+gwItem+`]}`), "1")
	if out["enabled"] != float64(1) || out["disabled"] != float64(0) || out["unknown"] != float64(0) {
		t.Fatalf("结果不对: %v", out)
	}
	if got := len(up.requestsTo(http.MethodPost, autoBillingHost, checkinPathCN, "")); got != 1 {
		t.Fatalf("可用号应签到一次，实际 %d", got)
	}
	if a := loadAuth(t, dir, "u-verify"); a.UID != "u-verify" {
		t.Fatalf("凭证未落盘: %+v", a)
	}
	if p.cfg.Pool.AuthByUID("u-verify") == nil {
		t.Fatal("可用号应在池中")
	}
}

// 刷新令牌被吊销（12153）：判不可用 → 禁用、不签到，notes 说明原因。
func TestImportVerifyUnusableDisables(t *testing.T) {
	p, up, _ := newLoginPanel(t)
	// 上游对刷新回 401 + 12153（与真实 invalid_grant 同形）；判定函数用真实实现，不替换。
	up.on(http.MethodPost, autoChatHost, "/v2/plugin/auth/token/refresh", "",
		autoFail(http.StatusUnauthorized, `{"code":12153,"msg":"refresh token revoked"}`))
	expired := `{"auth":{"accessToken":"at-rev","refreshToken":"rt-rev","expiresAt":1,"domain":"www.codebuddy.cn"},` +
		`"account":{"uid":"u-verify-bad","nickname":"已被吊销"}}`
	out := panelImport(t, p, []byte(`[`+expired+`]`), "1")
	if out["disabled"] != float64(1) || out["enabled"] != float64(0) {
		t.Fatalf("结果不对: %v", out)
	}
	st, ok := p.cfg.Pool.Status("u-verify-bad")
	if !ok || !st.Disabled {
		t.Fatalf("不可用号应留在池中并禁用: ok=%v st=%+v", ok, st)
	}
	if got := len(up.requestsTo(http.MethodPost, autoBillingHost, checkinPathCN, "")); got != 0 {
		t.Fatalf("不可用号不应签到，实际 %d", got)
	}
	notes, _ := out["notes"].([]any)
	if len(notes) == 0 {
		t.Fatalf("应说明禁用原因: %v", out)
	}
}

// 网络错误：未知、不禁用、不签到。
func TestImportVerifyUnknownNotDisabled(t *testing.T) {
	p, up, _ := newLoginPanel(t)
	p.cfg.Upstream.HTTP = &http.Client{Transport: importVerifyRefreshRT{base: rtFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial boom")
	})}}
	// 刷新端点应答后，第二步「用新令牌取账号」也要答；随后余额查询再失败（网络错误）。
	up.on(http.MethodGet, autoChatHost, loginAccountPathCN, "",
		autoOK(autoEnvelope(`{"uid":"u-verify","nickname":"验证号"}`)))
	overrideProbe(t, func(error) bool { return false }, nil, func(error) bool { return true })
	out := panelImport(t, p, []byte(`[`+gwItem+`]`), "1")
	if out["unknown"] != float64(1) || out["disabled"] != float64(0) {
		t.Fatalf("结果不对: %v", out)
	}
	if st, _ := p.cfg.Pool.Status("u-verify"); st.Disabled {
		t.Fatalf("网络错误不应禁用: %+v", st)
	}
	if got := len(up.requestsTo(http.MethodPost, autoBillingHost, checkinPathCN, "")); got != 0 {
		t.Fatalf("未知号不应签到，实际 %d", got)
	}
}

// verify=0：不做验证，保持旧语义（导入即入池），不出现 enabled/disabled 字段。
func TestImportVerifyDisabled(t *testing.T) {
	p, _, _ := newLoginPanel(t)
	out := panelImport(t, p, []byte(`[`+gwItem+`]`), "0")
	if out["verification_skipped"] != true || out["imported"] != float64(1) {
		t.Fatalf("结果不对: %v", out)
	}
	if _, ok := out["enabled"]; ok {
		t.Fatalf("关闭验证时不应出现 enabled: %v", out)
	}
}

// 401 后刷新成功：令牌被换新并写回磁盘，判可用。
func TestImportVerifyRefreshRecovers(t *testing.T) {
	p, up, dir := newLoginPanel(t)
	withImportRefresh(t, p)
	// 余额：第一次回 401，刷新后第二次正常。刷新端点与取账号端点走 ChatBase（chat.test），
	// 余额走 BillingBase（bill.test），三者在假上游上互不干扰。
	var resourceCalls atomic.Int32
	up.on(http.MethodPost, autoBillingHost, resourcePathCN, "", func(autoReq) (int, string) {
		if resourceCalls.Add(1) == 1 {
			return http.StatusUnauthorized, `{"code":401,"msg":"token expired"}`
		}
		return 200, loginResourceBody(50, 100)
	})
	// 刷新端点由 withImportRefresh 应答（at-refreshed / rt-refreshed）+ 官方第二步「用新令牌取账号」。
	up.on(http.MethodGet, autoChatHost, loginAccountPathCN, "",
		autoOK(autoEnvelope(`{"uid":"u-verify-refresh","nickname":"需刷新"}`)))
	// 可用号的后续余额查询与签到。
	up.on(http.MethodPost, autoBillingHost, resourcePathCN, "", autoOK(loginResourceBody(50, 100)))
	up.on(http.MethodPost, autoBillingHost, checkinPathCN, "", autoOK(autoEnvelope("{}")))
	item := `{"auth":{"accessToken":"at-old","refreshToken":"rt-old","expiresAt":1,"domain":"www.codebuddy.cn"},` +
		`"account":{"uid":"u-verify-refresh","nickname":"需刷新"}}`
	out := panelImport(t, p, []byte(`[`+item+`]`), "1")
	if out["enabled"] != float64(1) {
		t.Fatalf("刷新成功应判可用: %v", out)
	}
	a := loadAuth(t, dir, "u-verify-refresh")
	if a.AccessTokenValue() != "at-refreshed" || a.RefreshTokenValue() != "rt-refreshed" {
		t.Fatalf("刷新后的新令牌应写回磁盘，实际 at=%s rt=%s", a.AccessTokenValue(), a.RefreshTokenValue())
	}
}
