#!/usr/bin/env python3
"""wb-session-expiry-check.py — 判「服务端会话是硬失效还是长于 cookie 的 7 天」。

为什么需要它：cookie 的 expires 只是**浏览器端指令**。到 12-17 那天，jar 里的
session 自己就过期了，浏览器会直接丢弃、根本不发给服务端——直接注入只会测到
「cookie 过期」，测不到「服务端会话死没死」。

做法：--forge 把 jar 里所有 codebuddy.cn cookie 的 expires 改到未来（默认 +30 天），
让浏览器照样发出去，然后只打 /console/login/type 和 /home/，看服务端认不认。

判据：
  login/type = 200  → 服务端会话寿命 > cookie 7 天（cookie 只是客户端标记，可续）
  login/type = 401  → 服务端硬失效（7 天到期即死，兜底必须靠真授权续期）

全程只读：不点卡片、不 poll、不写 auths。

用法：
  scripts/wb-session-expiry-check.py --jar accounts/d9ed70fa-echo7s.jar --forge
  scripts/wb-session-expiry-check.py --uid d9ed70fa --forge
"""
import argparse
import glob
import json
import os
import shutil
import sys
import time

from playwright.sync_api import sync_playwright

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
JAR_DIR = os.path.join(REPO, "accounts")
TMP = os.path.expanduser("~/.wb-sessions/_expiry-check")
CB = "https://www.codebuddy.cn"


def die(m):
    print(f"✗ {m}", flush=True)
    sys.exit(1)


def pick_jar(uid8=None, explicit=None):
    if explicit:
        p = explicit if os.path.isabs(explicit) else os.path.join(REPO, explicit)
        if not os.path.exists(p):
            die(f"jar 不存在: {p}")
        return p
    if not uid8:
        die("要么给 --jar，要么给 --uid")
    for p in sorted(glob.glob(os.path.join(JAR_DIR, f"{uid8}*.jar")),
                    key=os.path.getmtime, reverse=True):
        try:
            if (json.load(open(p, encoding="utf-8")).get("cookies")):
                return p
        except Exception:
            continue
    die(f"没找到 {uid8} 的有效 jar")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--uid", default=None)
    ap.add_argument("--jar", default=None)
    ap.add_argument("--forge", action="store_true", help="把 codebuddy cookie 的 expires 改到未来")
    ap.add_argument("--forge-days", type=int, default=30)
    args = ap.parse_args()

    jar = pick_jar(args.uid, args.jar)
    d = json.load(open(jar, encoding="utf-8"))
    cookies = d.get("cookies") or []
    ls = []
    for o in d.get("origins") or []:
        if "codebuddy.cn" in (o.get("origin") or ""):
            ls.extend(o.get("localStorage") or [])

    print(f"== jar: {os.path.basename(jar)} cookies={len(cookies)} localStorage={len(ls)}")
    sess = [c for c in cookies if c.get("name") in ("session", "session_2")
            and "codebuddy" in (c.get("domain") or "")]
    for c in sess:
        e = c.get("expires") or 0
        ts = time.strftime("%m-%d %H:%M:%S", time.localtime(e)) if e > 0 else "session"
        print(f"   {c['name']} 原始 expires = {ts}")

    if args.forge:
        future = int(time.time()) + args.forge_days * 86400
        n = 0
        for c in cookies:
            if "codebuddy" in (c.get("domain") or ""):
                c["expires"] = future
                n += 1
        print(f"   [forge] 已把 {n} 个 codebuddy cookie 的 expires 改为 "
              f"{time.strftime('%Y-%m-%d', time.localtime(future))}（浏览器端指令，不影响服务端判断）")

    if not sess:
        die("jar 里没有 session/session_2 —— 这份 jar 不是登录态")

    shutil.rmtree(TMP, ignore_errors=True)
    os.makedirs(TMP, exist_ok=True)

    pw = sync_playwright().start()
    ctx = pw.chromium.launch_persistent_context(
        user_data_dir=TMP, headless=True, no_viewport=True,
        args=["--window-size=1200,900"])
    try:
        p = ctx.pages[0] if ctx.pages else ctx.new_page()
        p.goto(CB + "/home/", wait_until="domcontentloaded", timeout=30000)
        p.wait_for_timeout(700)
        ctx.add_cookies(cookies)
        p.evaluate("(items) => { for (const it of items) localStorage.setItem(it.name, it.value); }", ls)
        p.goto(CB + "/home/", wait_until="domcontentloaded", timeout=30000)
        p.wait_for_timeout(2500)

        st = p.evaluate("async () => (await fetch('/console/login/type',{credentials:'include'})).status")
        head = p.evaluate("(document.body.innerText||'').replace(/\\s+/g,' ').slice(0,80)")
        print(f"== /console/login/type = {st}")
        print(f"   首页: {head}")

        if st == 200:
            print("结论: 服务端会话仍然有效 —— cookie 的 7 天只是客户端指令，服务端寿命更长")
        elif st == 401:
            print("结论: 服务端已判会话失效 —— 7 天是硬失效，兜底必须靠真授权续期")
        else:
            print(f"结论: 状态异常（{st}），不能下判断")
        return 0
    finally:
        try:
            ctx.close()
            pw.stop()
        except Exception:
            pass


if __name__ == "__main__":
    sys.exit(main())
