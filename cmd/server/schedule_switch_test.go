// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

// schedule_switch_test.go 定时任务开关「缺省 true、显式 false 才关」：显式 false 必须真的关掉。
// 此前 Default() 预置 true 再被 normalize 回落，显式 false 永远无效（关闭写进配置也不生效）。
package main

import (
	"testing"
	"time"
)

func TestScheduleSwitchExplicitFalseWins(t *testing.T) {
	c, err := ParseConfig([]byte(`{"schedule":{"checkin_enabled":false,"balance_refresh_enabled":false}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if c.Schedule.CheckinEnabled {
		t.Fatal("显式 checkin_enabled=false 应关闭签到")
	}
	if c.Schedule.BalanceRefreshEnabled || c.BalanceRefreshInterval != 0 {
		t.Fatalf("显式 balance_refresh_enabled=false 应关闭余额刷新并有 0 interval: %v %v",
			c.Schedule.BalanceRefreshEnabled, c.BalanceRefreshInterval)
	}
	// 未出现的开关保持缺省 true。
	for name, v := range map[string]bool{
		"travel": c.Schedule.TravelEnabled, "keepalive": c.Schedule.KeepaliveEnabled,
		"activity": c.Schedule.ActivityEnabled, "growth": c.Schedule.GrowthEnabled,
		"blackcat": c.Schedule.BlackcatEnabled, "liveness": c.Schedule.LivenessEnabled,
	} {
		if !v {
			t.Fatalf("%s_enabled 缺省应为 true", name)
		}
	}
	// IncludeDisabledInTasks 缺省 false，不受这套逻辑影响。
	if c.Schedule.IncludeDisabledInTasks {
		t.Fatal("include_disabled_in_tasks 缺省应为 false")
	}
}

func TestScheduleSwitchDefaultsWhenAbsent(t *testing.T) {
	c, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !c.Schedule.CheckinEnabled || !c.Schedule.BalanceRefreshEnabled || c.BalanceRefreshInterval <= 0 {
		t.Fatalf("缺省应全部开启且 interval>0: checkin=%v balance=%v interval=%v",
			c.Schedule.CheckinEnabled, c.Schedule.BalanceRefreshEnabled, c.BalanceRefreshInterval)
	}
	if c.BalanceRefreshInterval != 5*time.Minute {
		t.Fatalf("余额刷新缺省 5m，实际 %v", c.BalanceRefreshInterval)
	}
}

// 面板保存配置走 ParseConfig：开关同样要能真正关掉。
func TestScheduleSwitchViaPanelSave(t *testing.T) {
	c, err := ParseConfig([]byte(`{"schedule":{"checkin_enabled":false}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if c.Schedule.CheckinEnabled {
		t.Fatal("保存后的配置里签到应保持关闭")
	}
}
