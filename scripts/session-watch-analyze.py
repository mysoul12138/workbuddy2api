#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""会话探针台账分析：把 probe.jsonl 变成「上游清理规则」能用的证据。

回答三个问题：
  1. 死亡时刻到底落在哪一刻？（用「最后一次探到活着 → 第一次探到死亡」的收敛窗口，
     再按 30 分钟分桶——全落同一桶 = 平台定时任务，散开 = 事件驱动。）
  2. 死之前那个号是什么状态？（空闲多久、当天请求数、距上次刷新多久 —— 与同期存活号对比）
  3. 是不是同一批清理？（死亡时刻 + requestId 是否成簇）

用法：
  python3 session-watch-analyze.py                 # 打印报告
  python3 session-watch-analyze.py --markdown      # 另存 data/session-watch/report.md
  python3 session-watch-analyze.py --last-hours 48 # 只看最近 N 小时
"""
from __future__ import annotations

import argparse
import collections
import glob
import json
import os
import statistics
import sys
import time

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
STATE_DIR = os.path.join(REPO, "data", "session-watch")


def fmt(ts: float | None, with_date: bool = True) -> str:
    if not ts:
        return "—"
    f = "%m-%d %H:%M:%S" if with_date else "%H:%M:%S"
    return time.strftime(f, time.localtime(ts))


def load_rows(state_dir: str):
    p = os.path.join(state_dir, "probe.jsonl")
    if not os.path.exists(p):
        sys.exit(f"没有 {p}，先跑一轮 session-watch.py --force")
    rows = []
    with open(p, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            try:
                rows.append(json.loads(line))
            except Exception:
                continue
    return rows


def death_events(rows, state_dir):
    """按号重建「活着→死亡」的收敛窗口。重登（mtime 变新）会让号重新活着，所以按时间顺序扫。"""
    by_uid = collections.defaultdict(list)
    for r in rows:
        by_uid[r["uid"]].append(r)
    events = []
    for uid, rs in by_uid.items():
        rs.sort(key=lambda r: r["ts"])
        last_alive = None
        for r in rs:
            if r["verdict"] == "alive" or r["http"] == 200:
                if last_alive is None or r["ts"] > last_alive:
                    last_alive = r["ts"]
            elif last_alive is not None:
                events.append({
                    "uid": uid, "nick": r.get("nick"), "dead_ts": r["ts"],
                    "last_alive_ts": last_alive, "window_min": round((r["ts"] - last_alive) / 60, 1),
                    "verdict": r["verdict"], "request_id": r.get("request_id", ""),
                    "idle_minutes": r.get("idle_minutes"), "today_requests": r.get("today_requests"),
                    "minutes_since_refresh": r.get("minutes_since_refresh"),
                })
                last_alive = None
    # 同一号短时间内多条死亡记录（后续探测）合并成一次事件
    merged = []
    for e in sorted(events, key=lambda e: e["dead_ts"]):
        if merged and merged[-1]["uid"] == e["uid"] and e["dead_ts"] - merged[-1]["dead_ts"] < 6 * 3600:
            continue
        merged.append(e)
    return merged


def bucket_hist(events):
    c = collections.Counter()
    for e in events:
        t = time.localtime(e["dead_ts"])
        # 30 分钟桶，锚点以死亡窗口的起点算更稳；这里按「首次探测到死亡」的时刻分桶
        c[f"{t.tm_hour:02d}:{(t.tm_min // 30) * 30:02d}"] += 1
    return c


def feature_compare(rows, events):
    """死亡号在「死前最后一次活着的探测」上的特征 vs 同期存活号的正常态。"""
    dead_last_alive = {}
    for e in events:
        dead_last_alive[e["uid"]] = e["last_alive_ts"]
    dead_feat, alive_feat = [], []
    for r in rows:
        if r["verdict"] != "alive" and r["http"] != 200:
            continue
        if r.get("idle_minutes") is None:
            continue
        is_last_alive_of_dead = dead_last_alive.get(r["uid"]) == r["ts"]
        (dead_feat if is_last_alive_of_dead else alive_feat).append(r)

    def summarize(name, rs):
        if not rs:
            print(f"  {name:<10} 样本 0")
            return
        idle = [r["idle_minutes"] for r in rs]
        req = [r.get("today_requests") or 0 for r in rs]
        refresh = [r["minutes_since_refresh"] for r in rs if r.get("minutes_since_refresh") is not None]
        print(f"  {name:<10} 样本 {len(rs):<4} 空闲min 中位 {statistics.median(idle):>7.1f}"
              f"（{min(idle):.0f}~{max(idle):.0f}）"
              f"  今日请求 中位 {statistics.median(req):>5.1f}"
              + (f"  距上次刷新h 中位 {statistics.median(refresh)/60:>5.1f}" if refresh else ""))

    print("\n【生存特征对比】")
    summarize("临死者", dead_feat)
    summarize("健康号", alive_feat)


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--state-dir", default=STATE_DIR)
    ap.add_argument("--markdown", action="store_true")
    ap.add_argument("--last-hours", type=float, default=0)
    args = ap.parse_args()

    rows = load_rows(args.state_dir)
    if args.last_hours:
        cut = time.time() - args.last_hours * 3600
        rows = [r for r in rows if r["ts"] >= cut]

    out = []
    def p(s=""):
        print(s)
        out.append(s)

    if not rows:
        p("没有探测记录")
        return 1

    span = f"{fmt(rows[0]['ts'])} → {fmt(rows[-1]['ts'])}"
    n_probe = len(rows)
    p(f"探测记录 {n_probe} 行，覆盖 {span}")
    uids = sorted({r["uid"] for r in rows})
    p(f"覆盖 {len(uids)} 个号")

    events = death_events(rows, args.state_dir)
    p(f"\n【死亡事件】{len(events)} 起")
    if events:
        p(f"  {'号':10}{'死亡时刻(首次探到)':20}{'最后活着':20}{'收敛窗口':>10}  死前空闲  今日请求  距刷新")
        for e in events:
            p(f"  {e['uid']:10}{fmt(e['dead_ts']):20}{fmt(e['last_alive_ts']):20}"
              f"{e['window_min']:>8.0f}min"
              f"{(e['idle_minutes'] if e['idle_minutes'] is not None else -1):>9.0f}m"
              f"{(e['today_requests'] or 0):>10}"
              f"{(e['minutes_since_refresh'] or 0) / 60:>8.1f}h")
        hist = bucket_hist(events)
        p("\n  死亡时刻分桶（30 分钟）：")
        for k in sorted(hist):
            p(f"    {k}  {'█' * hist[k]} {hist[k]}")
        p("\n  判据：全落同一桶 → 平台定时清理；散开 → 事件驱动（再看下面那组特征）")
        rids = [e["request_id"] for e in events if e["request_id"]]
        if rids:
            p(f"  requestId 样本：{', '.join(x[:13] for x in rids[:6])}")

    feature_compare(rows, events)

    # 死亡证据
    evs = sorted(glob.glob(os.path.join(args.state_dir, "deaths", "*.json")))
    p(f"\n【死亡证据】{len(evs)} 份（含完整响应头）")
    for f in evs[-6:]:
        try:
            d = json.load(open(f, encoding="utf-8"))
        except Exception:
            continue
        wa = ""
        for k, v in (d.get("headers") or {}).items():
            if "www-authenticate" in k.lower():
                wa = v
        p(f"  {d.get('captured_at')}  {d.get('uid')}  {d.get('verdict')}  {wa[:90]}")

    if args.markdown:
        path = os.path.join(args.state_dir, "report.md")
        with open(path, "w", encoding="utf-8") as f:
            f.write(f"# 会话存活观测报告\n\n生成于 {time.strftime('%Y-%m-%d %H:%M:%S')}\n\n")
            f.write("```\n" + "\n".join(out) + "\n```\n")
        print(f"\n已写入 {path}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
