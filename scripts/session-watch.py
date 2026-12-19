#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""workbuddy 会话存活探针（只读）。

为什么要有它
------------
上游吊销会话回的是 401 + `WWW-Authenticate: … Session has been revoked`，而这个动作
**发生在本地完全没有请求的时候**（实测：23:48 最后一次 200，10:00 已经 401，中间十小时
零请求）。网关日志只记录「我们发出的请求」，永远看不到「谁在哪一刻被杀的」，所以掉号
始终只能知道一个十小时的窗口，反推不出上游的清理规则。

这个探针补的就是这一段：按固定节奏对每个号打一发**只读 GET /v2/accounts**，
记录 (时刻, uid, http, requestId, WWW-Authenticate)，把死亡时刻钉到分钟级。

三个观测点
----------
1. **死亡时刻**：15 分钟一探；05:00–11:00（已知死亡窗口）加密到 5 分钟。
2. **批次指纹**：判定死亡时把完整响应头 + body 落盘到 deaths/，事后可比对 requestId
   是否落在同一批次，判断是不是「一次批量清理」。
3. **生存特征**：每一行都带上「距上次业务请求多少分钟 / 今天请求数 / 距上次刷新多久 /
   AT·RT 还剩几天」，攒几天就能拿「死」和「活」两组做对比。

安全边界（硬约束）
------------------
* 只读 GET，**绝不 refresh、绝不写 auths/**。refresh 会轮换 RT，探针不写回就等于白烧一次
  轮换；对健康号刷还可能把上一代 RT 作废。
* 不打印任何 token。
* 已死的号降频到每小时一次，重登（auth 文件 mtime 变新）后自动恢复全频。
* 代理环境变量一律绕开（`ProxyHandler({})`）：本机 Clash 会让本地探测变 502。

用法
----
  python3 session-watch.py --force        # 立刻跑一轮（忽略排程闸）
  python3 session-watch.py                # 按排程闸决定跑不跑（launchd 每 5 分钟调）
  python3 session-watch.py --report       # 打印当前台账（不探测）
"""
from __future__ import annotations

import argparse
import glob
import json
import os
import re
import sys
import time
import urllib.error
import urllib.request

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DEFAULT_AUTH_DIR = os.path.join(REPO, "auths")
DEFAULT_STATE_DIR = os.path.join(REPO, "data", "session-watch")
DEFAULT_GATEWAY_LOG = os.path.expanduser("~/hermes-sessions/svc-console/logs/workbuddy2api.log")

CN_BASE = "https://copilot.tencent.com"
GLOBAL_BASE = "https://www.workbuddy.ai"

# 探针节奏（秒）
INTERVAL_NORMAL = 15 * 60      # 平常 15 分钟
INTERVAL_WINDOW = 5 * 60       # 死亡窗口内 5 分钟
WINDOW_HOURS = (5, 10)         # 05:00–10:59（inclusive）
DEAD_REPROBE = 60 * 60         # 已死的号每小时确认一次

# 绕开代理：本机 Clash TUN + 环境变量残留会让 urllib 回 502
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def now() -> float:
    return time.time()


def fmt(ts: float | None) -> str:
    if not ts:
        return "—"
    return time.strftime("%m-%d %H:%M:%S", time.localtime(ts))


def ensure_dir(p: str) -> None:
    os.makedirs(p, exist_ok=True)


def load_json(path: str, default):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except Exception:
        return default


def save_json(path: str, obj) -> None:
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(obj, f, ensure_ascii=False, indent=1)
    os.replace(tmp, path)


# ---------------------------------------------------------------- 账号

def load_accounts(auth_dir: str):
    out = []
    for p in sorted(glob.glob(os.path.join(auth_dir, "workbuddy-*.json"))):
        try:
            with open(p, encoding="utf-8") as f:
                d = json.load(f)
        except Exception:
            continue
        a, acc = d.get("auth") or {}, d.get("account") or {}
        at = a.get("accessToken") or ""
        if not at:
            continue
        out.append({
            "uid": (acc.get("uid") or "")[:8],
            "uid_full": acc.get("uid") or "",
            "nick": str(acc.get("nickname") or "")[:14],
            "realm": a.get("realm") or "cn",
            "at": at,
            "path": p,
            "mtime": os.path.getmtime(p),
            "lastRefreshAt": a.get("lastRefreshAt") or 0,
            "expiresAt": a.get("expiresAt") or 0,
            "refreshExpiresAt": a.get("refreshExpiresAt") or 0,
        })
    return out


def classify(status: int, headers) -> str:
    wa = ""
    for k, v in (headers.items() if headers else []):
        if k.lower() == "www-authenticate":
            wa = v
            break
    low = wa.lower()
    if status == 200:
        return "alive"
    if "session has been revoked" in low:
        return "revoked"
    if "expired_token" in low:
        return "expired"
    if status == 401 and not wa:
        return "401_no_waa"
    if status in (401, 403):
        return f"http{status}_other"
    return f"http{status}"


def probe(a) -> dict:
    base = GLOBAL_BASE if a["realm"] == "global" else CN_BASE
    req = urllib.request.Request(
        base + "/v2/accounts",
        headers={
            "Authorization": "Bearer " + a["at"],
            "User-Agent": "WorkBuddy/5.12.3 WorkBuddy/5.12.3 CLI/2.137.1",
            "X-CodeBuddy-Request": "1",
            "X-User-Id": a["uid_full"],
            "Origin": "https://www.codebuddy.cn" if a["realm"] != "global" else "https://www.workbuddy.ai",
            "Accept": "application/json",
        },
    )
    t0 = time.time()
    try:
        r = OPENER.open(req, timeout=20)
        body = r.read(4096)
        return {"status": r.status, "headers": dict(r.headers), "body": body.decode("utf-8", "replace"),
                "latency_ms": int((time.time() - t0) * 1000)}
    except urllib.error.HTTPError as e:
        try:
            body = e.read(4096).decode("utf-8", "replace")
        except Exception:
            body = ""
        return {"status": e.code, "headers": dict(e.headers or {}), "body": body,
                "latency_ms": int((time.time() - t0) * 1000)}
    except Exception as e:
        return {"status": None, "headers": {}, "body": "", "error": type(e).__name__,
                "latency_ms": int((time.time() - t0) * 1000)}


# ---------------------------------------------------------------- 网关日志特征

def gateway_features(log_path: str, today: str) -> dict:
    """从网关日志尾部提取每个号的「距上次业务请求」与「今天请求数」。

    日志行形如：[HH:MM:SS] 2026/12/10 10:00:22 activity xxx(4fc596a4): ...
    只读尾部 4000 行即可覆盖最近几小时；取不到就返回空特征（不阻断探测）。
    """
    feat = {}
    try:
        with open(log_path, encoding="utf-8", errors="replace") as f:
            lines = f.readlines()[-4000:]
    except Exception:
        return feat
    row = re.compile(r"^\[\d\d:\d\d:\d\d\] (2026/\d\d/\d\d) (\d\d:\d\d:\d\d)")
    uid_re = re.compile(r"\(([0-9a-f]{8})\)")
    for line in lines:
        m = row.match(line)
        if not m:
            continue
        u = uid_re.search(line)
        if not u:
            continue
        uid = u.group(1)
        ts_str = f"{m.group(1)[5:]} {m.group(2)}"   # 12/10 10:00:22
        try:
            ts = time.mktime(time.strptime("2026/" + ts_str, "%Y/%m/%d %H:%M:%S"))
        except Exception:
            continue
        st = feat.setdefault(uid, {"last_ts": 0, "today": 0, "today_ok": 0})
        if ts > st["last_ts"]:
            st["last_ts"] = ts
        if m.group(1)[5:] == today:
            st["today"] += 1
            if " 200 " in line or "| 200 |" in line:
                st["today_ok"] += 1
    return feat


# ---------------------------------------------------------------- 主流程

def run_once(args) -> int:
    state_dir = args.state_dir
    ensure_dir(state_dir)
    ensure_dir(os.path.join(state_dir, "deaths"))
    state_path = os.path.join(state_dir, "state.json")
    rows_path = os.path.join(state_dir, "probe.jsonl")
    status_path = os.path.join(state_dir, "status.json")

    state = load_json(state_path, {"last_run": 0, "accounts": {}})
    accts = load_accounts(args.auth_dir)
    if not accts:
        print("没有账号可探", file=sys.stderr)
        return 2

    ts = now()
    today = time.strftime("%m/%d", time.localtime(ts))
    feat = gateway_features(args.gateway_log, today)

    rows = []
    for a in accts:
        prev = state["accounts"].get(a["uid"], {})
        was_dead = bool(prev.get("dead"))
        relogged = a["mtime"] > (prev.get("dead_mtime") or 0) + 1
        if was_dead and not relogged and ts - (prev.get("last_probe") or 0) < DEAD_REPROBE:
            continue                      # 已死且没重登：降频跳过

        r = probe(a)
        verdict = classify(r["status"], r["headers"]) if r["status"] else "error"
        f = feat.get(a["uid"], {})
        idle_min = round((ts - f["last_ts"]) / 60, 1) if f.get("last_ts") else None
        row = {
            "ts": int(ts),
            "time": fmt(ts),
            "uid": a["uid"],
            "nick": a["nick"],
            "realm": a["realm"],
            "http": r["status"],
            "verdict": verdict,
            "request_id": r["headers"].get("X-Request-Id") or r["headers"].get("X-Request-ID") or "",
            "latency_ms": r["latency_ms"],
            "idle_minutes": idle_min,
            "today_requests": f.get("today"),
            "last_activity": int(f["last_ts"]) if f.get("last_ts") else None,
            "minutes_since_refresh": round((ts - a["lastRefreshAt"]) / 60, 1) if a["lastRefreshAt"] else None,
            "at_days_left": round((a["expiresAt"] - ts) / 86400, 2) if a["expiresAt"] else None,
            "rt_days_left": round((a["refreshExpiresAt"] - ts) / 86400, 2) if a["refreshExpiresAt"] else None,
        }
        rows.append(row)

        alive = r["status"] == 200
        ent = state["accounts"].setdefault(a["uid"], {})
        ent.update({"nick": a["nick"], "last_probe": ts, "last_http": r["status"],
                    "last_verdict": verdict})
        if alive:
            if was_dead:
                ent["dead"] = False
                ent["recovered_at"] = ts
            ent["last_alive"] = ts
            ent.pop("dead_at", None)
        else:
            if not was_dead:
                ent["dead"] = True
                ent["dead_at"] = ts
                ent["dead_mtime"] = a["mtime"]
            # 死亡证据只落一次（同一 mtime 段）
            ev_path = os.path.join(state_dir, "deaths", f"{int(ts)}-{a['uid']}.json")
            if not prev.get("evidence_path"):
                evidence = {
                    "captured_at": fmt(ts),
                    "uid": a["uid"],
                    "nick": a["nick"],
                    "status": r["status"],
                    "verdict": verdict,
                    "headers": r["headers"],
                    "body_head": (r.get("body") or "")[:2000],
                    "features": row,
                    "gateway_feature": f,
                }
                if not os.path.exists(ev_path):
                    save_json(ev_path, evidence)
                ent["evidence_path"] = ev_path

    with open(rows_path, "a", encoding="utf-8") as fh:
        for row in rows:
            fh.write(json.dumps(row, ensure_ascii=False) + "\n")

    state["last_run"] = ts
    save_json(state_path, state)

    snap = {uid: {"nick": v.get("nick"), "dead": bool(v.get("dead")),
                  "last_alive": fmt(v.get("last_alive")), "dead_at": fmt(v.get("dead_at")),
                  "verdict": v.get("last_verdict")}
            for uid, v in state["accounts"].items()}
    save_json(status_path, {"updated": fmt(ts), "accounts": snap,
                            "alive": sum(1 for v in snap.values() if not v["dead"]),
                            "dead": sum(1 for v in snap.values() if v["dead"])})

    for row in rows:
        line = f"{row['time']}  {row['uid']}  {str(row['http']):>4}  {row['verdict']:<12}"
        if row["idle_minutes"] is not None:
            line += f"  空闲{row['idle_minutes']:>7.1f}min"
        if row["today_requests"] is not None:
            line += f"  今日{row['today_requests']:>3}次"
        print(line)
    return 0


def should_run(state_path: str, force: bool) -> bool:
    if force:
        return True
    st = load_json(state_path, {})
    last = st.get("last_run") or 0
    hour = time.localtime().tm_hour
    in_window = WINDOW_HOURS[0] <= hour <= WINDOW_HOURS[1]
    need = INTERVAL_WINDOW if in_window else INTERVAL_NORMAL
    return (now() - last) >= need - 30      # 容差 30s，抵 launchd 抖动


def report(state_dir: str) -> None:
    status_path = os.path.join(state_dir, "status.json")
    rows_path = os.path.join(state_dir, "probe.jsonl")
    st = load_json(status_path, {})
    if not st:
        print("还没有探针数据，先跑一轮：python3 session-watch.py --force")
        return
    print(f"台账更新于 {st.get('updated')}   活着 {st.get('alive')} / 死 {st.get('dead')}")
    print(f"{'uid':10}{'昵称':14}{'状态':6}{'最后活着':18}{'死亡时刻':18}判据")
    for uid, v in sorted(st["accounts"].items(), key=lambda kv: (kv[1]["dead"], kv[0])):
        print(f"{uid:10}{str(v['nick'])[:12]:14}{'死' if v['dead'] else '活':6}"
              f"{str(v['last_alive']):18}{str(v['dead_at']):18}{v['verdict']}")
    n = sum(1 for _ in open(rows_path, encoding="utf-8")) if os.path.exists(rows_path) else 0
    print(f"\n探测记录 {n} 行 → {rows_path}")
    deaths = sorted(glob.glob(os.path.join(state_dir, "deaths", "*.json")))
    print(f"死亡证据 {len(deaths)} 份 → {os.path.join(state_dir, 'deaths')}")


def main() -> int:
    ap = argparse.ArgumentParser(description="workbuddy 会话存活探针（只读）")
    ap.add_argument("--auth-dir", default=DEFAULT_AUTH_DIR)
    ap.add_argument("--state-dir", default=DEFAULT_STATE_DIR)
    ap.add_argument("--gateway-log", default=DEFAULT_GATEWAY_LOG)
    ap.add_argument("--force", action="store_true", help="忽略排程闸，立刻探一轮")
    ap.add_argument("--report", action="store_true", help="只打印台账，不探测")
    args = ap.parse_args()

    if args.report:
        report(args.state_dir)
        return 0
    if not should_run(os.path.join(args.state_dir, "state.json"), args.force):
        return 0
    return run_once(args)


if __name__ == "__main__":
    sys.exit(main())
