#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
# SPDX-License-Identifier: AGPL-3.0-only
# 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/yreidev/workbuddy2api-panel

"""把一台网关的凭证迁移到另一台：拉取 → 交给目标网关验证 → 只把可用的导入。

目标网关需要本版本（提供 /panel/api/accounts/migrate、/panel/api/accounts/export/count）。
验证发生在目标网关本机（出站线路与真实请求一致），源网关只被读取。

用法：
    python3 scripts/migrate_accounts.py --source URL --source-key KEY --target URL --target-key KEY

常用参数：
    --dry-run         只分拣、不导入（默认就是只读：不带 --run 即干跑）
    --run             真正导入可用的号，并做签到等使用类动作
    --uids a,b,c      只迁移指定账号（缺省为源网关全部账号）
    --no-verify       跳过验证，全部按可用处理（仅源网关本身已确认可用时使用）
    --report PATH     把完整迁移报告写进文件（含每个号的原因）
    --json            标准输出换成机器可读的摘要 JSON

退出码：0 = 成功；1 = 有账号未能导入；2 = 参数或网络错误。
"""

import argparse
import json
import sys
import urllib.error
import urllib.request

TIMEOUT = 1800  # 整次迁移上限（秒）：目标网关按号串行验证，大池也够


def call(base, key, method, path, body=None, timeout=TIMEOUT):
    data = None
    headers = {"Authorization": "Bearer " + key, "Accept": "application/json"}
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(base.rstrip("/") + path, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read()
    except urllib.error.HTTPError as e:
        detail = e.read().decode("utf-8", "replace")[:400]
        raise RuntimeError("%s %s → HTTP %d：%s" % (method, path, e.code, detail))
    except urllib.error.URLError as e:
        raise RuntimeError("%s %s 失败：%s" % (method, path, e.reason))
    return json.loads(raw.decode("utf-8"))


def summarize(report, indent=0):
    pad = " " * indent
    lines = []
    lines.append("%s源网关 %s：共 %d 个账号（验证=%s）" % (
        pad, report.get("source", ""), report.get("total", 0), "开" if report.get("verified") else "关"))
    for key, title in (("ready", "可用"), ("unusable", "不可用"), ("unknown", "未能确认")):
        items = report.get(key) or []
        lines.append("%s  %s：%d 个" % (pad, title, len(items)))
        for it in items:
            extra = it.get("reason") or it.get("detail") or ""
            line = "%s    - %s %s" % (pad, it.get("nickname") or it.get("uid"), "(%s)" % extra if extra else "")
            lines.append(line.rstrip())
    applied = report.get("applied")
    if applied:
        lines.append("%s应用结果：导入 %d，可用 %d，不可用 %d，失败 %d" % (
            pad, applied.get("imported", 0), applied.get("enabled", 0),
            applied.get("disabled", 0), applied.get("failed", 0)))
        for err in applied.get("errors") or []:
            lines.append("%s  ! %s" % (pad, err))
    return "\n".join(lines)


def main():
    ap = argparse.ArgumentParser(description="把凭证从一台网关迁移到另一台（只迁移可用的号）")
    ap.add_argument("--source", required=True, help="源网关地址，例如 http://10.0.1.36:7863")
    ap.add_argument("--source-key", required=True, help="源网关管理员 api_key")
    ap.add_argument("--target", required=True, help="目标网关地址")
    ap.add_argument("--target-key", required=True, help="目标网关管理员 api_key")
    ap.add_argument("--uids", default="", help="只迁移这些账号（逗号分隔），缺省为全部")
    ap.add_argument("--run", action="store_true", help="真正导入可用账号（缺省为只读演练）")
    ap.add_argument("--no-verify", action="store_true", help="跳过验证，全部按可用处理")
    ap.add_argument("--proxy-pool", default="", help="导入后被迁移的号放进哪个代理池（none = 不绑）")
    ap.add_argument("--report", default="", help="把完整报告写进这个文件")
    ap.add_argument("--json", action="store_true", help="输出机器可读摘要")
    args = ap.parse_args()

    try:
        # 先确认目标网关支持迁移接口：count 接口还在时才继续（避免把整批凭证传过去再失败）。
        call(args.target, args.target_key, "GET", "/panel/api/accounts/export/count", timeout=30)
    except RuntimeError as e:
        print("目标网关不可用或版本过旧：%s" % e, file=sys.stderr)
        return 2

    body = {
        "source_url": args.source,
        "source_key": args.source_key,
        "all": not args.uids,
        "uids": [u.strip() for u in args.uids.split(",") if u.strip()],
        "verify": not args.no_verify,
        "run": args.run,
        "proxy_pool": args.proxy_pool,
    }
    try:
        report = call(args.target, args.target_key, "POST", "/panel/api/accounts/migrate", body)
    except RuntimeError as e:
        print("迁移失败：%s" % e, file=sys.stderr)
        return 2

    if args.report:
        with open(args.report, "w", encoding="utf-8") as f:
            json.dump(report, f, ensure_ascii=False, indent=2)
            f.write("\n")

    if args.json:
        out = {
            "total": report.get("total"),
            "ready": len(report.get("ready") or []),
            "unusable": len(report.get("unusable") or []),
            "unknown": len(report.get("unknown") or []),
            "applied": report.get("applied"),
        }
        print(json.dumps(out, ensure_ascii=False))
    else:
        print(summarize(report))

    applied = report.get("applied")
    if applied and applied.get("failed"):
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())