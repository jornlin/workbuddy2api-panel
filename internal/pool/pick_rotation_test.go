// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

package pool

import (
	"testing"
	"time"

	"github.com/yreidev/workbuddy2api-panel/internal/auth"
)

// 轮转选号（PickExcludingForRealmHealthy）没有 healthy 号时返回 nil，不许借「全冷却兜底」
// 把冷却里的号（尤其是刚被本轮罚进去的号）拉回来重打；普通选号入口保留兜底语义不变。
func TestPickHealthyNoCoolingFallback(t *testing.T) {
	a := &auth.Auth{UID: "a", AccessToken: "at-a", ExpiresAt: 9999999999}
	b := &auth.Auth{UID: "b", AccessToken: "at-b", ExpiresAt: 9999999999}
	p := New("")
	p.Add(a)
	p.Add(b)
	p.Cooldown("a", CoolSoft, time.Minute, "429 rate limit")

	// b 还在：健康口径两个入口都能选到 b，且不选冷却中的 a。
	if got := p.PickExcludingForRealmHealthy(nil, "m", ""); got == nil || got.UID != "b" {
		t.Fatalf("健康口径应选到 b，got %+v", got)
	}

	// 都冷却：健康口径返回 nil；普通入口回落兜底仍能选中号——证明两个入口语义确实不同。
	p.Cooldown("b", CoolSoft, 2*time.Minute, "429 rate limit")
	if got := p.PickExcludingForRealmHealthy(nil, "m", ""); got != nil {
		t.Fatalf("全冷却时健康口径应返回 nil，got %+v", got)
	}
	if got := p.PickExcludingForRealm(nil, "m", ""); got == nil {
		t.Fatal("普通口径应回落全冷却兜底")
	}

	// tried 照样生效：两个号都在 tried 里（即都试过）时返回 nil。
	if got := p.PickExcludingForRealmHealthy(map[string]bool{"a": true, "b": true}, "m", ""); got != nil {
		t.Fatalf("tried 排空后应返回 nil，got %+v", got)
	}
}
