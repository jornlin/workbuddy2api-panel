// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

package panel

// migrate_test.go 全量导出 / count / 迁移分拣。源网关用 httptest 起一个假面板（只实现
// export、export/count 两个接口），不连外网。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yreidev/workbuddy2api-panel/internal/auth"
)

// authedPost 带面板密钥发一次 POST。
func authedPost(t *testing.T, p *Panel, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	p.ServeHTTP(rec, req)
	return rec
}

// postGet 发一次 GET 请求到面板。
func postGet(t *testing.T, p *Panel, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// fullEthAuth 造一个有效期内、指定 uid 的网关凭证。
func fullEthAuth(uid string) *auth.Auth {
	return &auth.Auth{UID: uid, AccessToken: "at-" + uid, RefreshToken: "rt-" + uid,
		ExpiresAt: 1900000000, Domain: "copilot.tencent.com"}
}

// TestExportAllAndCount 全量导出按 UID 排序、与 count 一致；显式 uids 仍可用。
func TestExportAllAndCount(t *testing.T) {
	p, _ := newIOPanel(t, fullEthAuth("b1"), fullEthAuth("a1"), fullEthAuth("c1"))

	// count 是 GET 接口，postJSON 只发 POST，这里直接发 GET。
	rec := postGet(t, p, "/panel/api/accounts/export/count")
	autoWantCode(t, rec, 200)
	if out := autoDecode(t, rec); out["total"] != float64(3) {
		t.Fatalf("count: %v", out)
	}

	rec = postJSON(t, p, "/panel/api/accounts/export", `{"all":true}`)
	autoWantCode(t, rec, 200)
	var exp struct {
		Accounts []map[string]any `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &exp); err != nil || len(exp.Accounts) != 3 {
		t.Fatalf("全量导出: %v %s", err, rec.Body)
	}
	if docUID(exp.Accounts[0]) != "a1" || docUID(exp.Accounts[2]) != "c1" {
		t.Fatalf("应按 uid 排序: %v %v", docUID(exp.Accounts[0]), docUID(exp.Accounts[2]))
	}

	if rec := postJSON(t, p, "/panel/api/accounts/export", `{"uids":["a1"]}`); rec.Code != 200 {
		t.Fatalf("按 uid 导出: %d", rec.Code)
	}
	if rec := postJSON(t, p, "/panel/api/accounts/export", `{}`); rec.Code != 400 {
		t.Fatalf("空请求应 400: %d", rec.Code)
	}
}

// fakeSource 模拟源网关的面板：/count 与 /export，检查 Bearer。
func fakeSource(t *testing.T, key string, docs []map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"bad key"}`))
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/panel/api/accounts/export/count":
			_ = json.NewEncoder(w).Encode(map[string]any{"total": len(docs)})
		case r.Method == http.MethodPost && r.URL.Path == "/panel/api/accounts/export":
			_ = json.NewEncoder(w).Encode(map[string]any{"accounts": docs})
		default:
			w.WriteHeader(404)
		}
	}))
}

// TestMigrateDryRunClassifies 迁移（只读模式）按「能不能用」分拣：可用 / 刷新被拒 / 未知；
// 且源网关上的坏号不会被写进本机。
func TestMigrateDryRunClassifies(t *testing.T) {
	// 源网关凭证：ok 有效期内（余额正常）；bad 有效期已过（刷新被拒）；net 有效期已过（刷新端点网络错误）。
	good := map[string]any{"auth": map[string]any{"accessToken": "at-ok", "refreshToken": "rt-ok", "expiresAt": 1900000000, "domain": "copilot.tencent.com"},
		"account": map[string]any{"uid": "ok", "nickname": "可用"}}
	bad := map[string]any{"auth": map[string]any{"accessToken": "at-bad", "refreshToken": "rt-bad", "expiresAt": 1, "domain": "copilot.tencent.com"},
		"account": map[string]any{"uid": "bad", "nickname": "已被吊销"}}
	src := fakeSource(t, "src-key", []map[string]any{good, bad})
	t.Cleanup(src.Close)

	// 目标面板：余额接口对所有请求回 400（与假上游默认一致），但 good 是有效期内→会直接查余额。
	// login 面板本身就用 autoBillingHost / autoChatHost 作为余额与 chat 基址，这里只登记两条路由。
	p, up, dir := newLoginPanel(t)
	up.on(http.MethodPost, autoBillingHost, resourcePathCN, "", autoOK(loginResourceBody(10, 100)))
	up.on(http.MethodPost, autoChatHost, "/v2/plugin/auth/token/refresh", "",
		autoFail(http.StatusUnauthorized, `{"code":12153,"msg":"refresh token revoked"}`))

	body := `{"source_url":"` + src.URL + `","source_key":"src-key","all":true,"run":false}`
	rec := postJSON(t, p, "/panel/api/accounts/migrate", body)
	autoWantCode(t, rec, 200)
	var rep struct {
		Total    int                             `json:"total"`
		Ready    []struct{ UID, Verdict string } `json:"ready"`
		Unusable []struct{ UID, Verdict string } `json:"unusable"`
		Unknown  []struct{ UID, Verdict string } `json:"unknown"`
		Applied  map[string]any                  `json:"applied"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatalf("解析报告: %v %s", err, rec.Body)
	}
	if rep.Total != 2 || len(rep.Ready) != 1 || rep.Ready[0].UID != "ok" {
		t.Fatalf("ready 不对: %s", rec.Body)
	}
	if len(rep.Unusable) != 1 || rep.Unusable[0].UID != "bad" {
		t.Fatalf("unusable 不对: %s", rec.Body)
	}
	if rep.Applied != nil {
		t.Fatalf("run=false 不应有 applied: %v", rep.Applied)
	}
	// 只读：本机不应出现任何凭证文件。
	for _, uid := range []string{"ok", "bad"} {
		if _, err := os.Stat(filepath.Join(dir, "workbuddy-"+uid+".json")); err == nil {
			t.Fatalf("run=false 不应写本机凭证: %s", uid)
		}
	}
}

// TestMigrateRunImportsReady 迁移并应用：只有可用的号进池、落盘，并做签到。
func TestMigrateRunImportsReady(t *testing.T) {
	good := map[string]any{"auth": map[string]any{"accessToken": "at-ok", "refreshToken": "rt-ok", "expiresAt": 1900000000, "domain": "copilot.tencent.com"},
		"account": map[string]any{"uid": "ok", "nickname": "可用"}}
	src := fakeSource(t, "src-key", []map[string]any{good})
	t.Cleanup(src.Close)

	p, up, dir := newLoginPanel(t)
	up.on(http.MethodPost, autoBillingHost, resourcePathCN, "", autoOK(loginResourceBody(10, 100)))
	up.on(http.MethodPost, autoBillingHost, checkinPathCN, "", autoOK(autoEnvelope("{}")))

	body := `{"source_url":"` + src.URL + `","source_key":"src-key","all":true,"run":true}`
	rec := postJSON(t, p, "/panel/api/accounts/migrate", body)
	autoWantCode(t, rec, 200)
	var rep struct {
		Applied map[string]any `json:"applied"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatalf("解析报告: %v %s", err, rec.Body)
	}
	if rep.Applied["imported"] != float64(1) || rep.Applied["enabled"] != float64(1) {
		t.Fatalf("应用结果不对: %v", rep.Applied)
	}
	a := loadAuth(t, dir, "ok")
	if a.AccessTokenValue() != "at-ok" {
		t.Fatalf("凭证应落盘: %+v", a)
	}
	if got := len(up.requestsTo(http.MethodPost, autoBillingHost, checkinPathCN, "")); got != 1 {
		t.Fatalf("可用号应签到一次，实际 %d", got)
	}
}

// TestMigrateRejects 请求校验：缺 key、key 等于当前网关、非法协议、源网关 401。
func TestMigrateRejects(t *testing.T) {
	// 面板鉴权用 newLoginPanel 的默认（无鉴权），这里只验证迁移接口自身的入参校验。
	p, _, _ := newLoginPanel(t)
	if rec := postJSON(t, p, "/panel/api/accounts/migrate", `{"source_url":"http://x","all":true}`); rec.Code != 400 {
		t.Fatalf("缺 key: %d", rec.Code)
	}
	if rec := postJSON(t, p, "/panel/api/accounts/migrate", `{"source_url":"ftp://x","source_key":"k","all":true}`); rec.Code != 400 {
		t.Fatalf("非法协议: %d", rec.Code)
	}
	if rec := postJSON(t, p, "/panel/api/accounts/migrate", `{"source_url":"http://x","source_key":"k","verify":false}`); rec.Code != 400 {
		t.Fatalf("既无 uids 也无 all: %d", rec.Code)
	}
	// 指向自己：源密钥等于当前网关密钥时拒绝（该面板设了密钥，请求要带它才能过面板鉴权）。
	q, _, _ := newLoginPanel(t)
	q.cfg.APIKey = "self-key"
	if rec := authedPost(t, q, "/panel/api/accounts/migrate", "self-key",
		`{"source_url":"http://x","source_key":"self-key","all":true}`); rec.Code != 400 {
		t.Fatalf("指向自己: %d %s", rec.Code, rec.Body)
	}

	src := fakeSource(t, "right", nil)
	t.Cleanup(src.Close)
	if rec := postJSON(t, p, "/panel/api/accounts/migrate", `{"source_url":"`+src.URL+`","source_key":"wrong","all":true}`); rec.Code != 502 {
		t.Fatalf("源网关 401 应 502: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(src.URL, "http://") {
		t.Fatal("测试源地址")
	}
}
