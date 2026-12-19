#!/usr/bin/env python3
"""wb-page-probe.py — 注入 jar 打开 CLI 授权页，只看页面状态，不点击不写文件。

为什么单独做：`wb-reauth.py` 会先校验 /console/login/type，401 就直接退出，看不到
授权页那一面。而授权页（copilot.tencent.com/login）和 /console/login/type 是两个不同的
判定面——控制台接口 401，不代表授权页里没有账号卡。

用法：
  python3 scripts/wb-page-probe.py --jar accounts/xxx.jar --headed --wait 45
"""
import argparse
import glob
import json
import os
import subprocess
import sys
import time

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
ACCOUNTS = os.path.join(REPO, "accounts")
LOGIN_BIN = os.path.join(REPO, ".build", "login")
CB = "https://www.codebuddy.cn"


def pick_jar(uid=None, jar=None):
    if jar:
        return jar if os.path.isabs(jar) else os.path.join(REPO, jar)
    if not uid:
        return None
    cands = sorted(glob.glob(os.path.join(ACCOUNTS, f"{uid}*.jar")),
                   key=os.path.getmtime, reverse=True)
    return cands[0] if cands else None


def get_auth_url():
    r = subprocess.run([LOGIN_BIN, "--realm=cn", "url"], cwd=REPO,
                       capture_output=True, text=True, input="y\n", timeout=60)
    lines = [x for x in (r.stdout or "").strip().splitlines() if x.strip()]
    url = lines[-1] if lines else ""
    if not url.startswith("http"):
        print("✗ 拿授权地址失败:", ((r.stderr or r.stdout) or "")[:200])
        sys.exit(2)
    return url


def main():
    ap = argparse.ArgumentParser(description="注入 jar 看授权页状态，不点击不写文件")
    ap.add_argument("--uid", help="uid 前 8 位")
    ap.add_argument("--jar", help="直接指定 jar")
    ap.add_argument("--headed", action="store_true", help="开有头窗口（默认无头）")
    ap.add_argument("--wait", type=int, default=45, help="观察多少秒")
    args = ap.parse_args()

    jar = pick_jar(args.uid, args.jar)
    if not jar or not os.path.exists(jar):
        print(f"✗ 找不到 jar（uid={args.uid} jar={args.jar}）")
        return 2

    doc = json.load(open(jar, encoding="utf-8"))
    raw = doc.get("cookies") or []
    cookies = [{k: v for k, v in c.items() if not k.startswith("_")} for c in raw]
    ls = [i for o in (doc.get("origins") or []) for i in (o.get("localStorage") or [])]
    print(f"== jar: {os.path.basename(jar)} cookies={len(cookies)} localStorage={len(ls)}")

    url = get_auth_url()
    print(f"== 授权地址: {url[:80]}…")

    from playwright.sync_api import sync_playwright

    prof = os.path.join(os.path.expanduser("~/.wb-sessions"), "_probe")
    os.makedirs(prof, exist_ok=True)
    pw = sync_playwright().start()
    ctx = None
    try:
        ctx = pw.chromium.launch_persistent_context(
            user_data_dir=prof, headless=not args.headed, no_viewport=True,
            args=["--window-size=1512,1000", "--window-position=80,60",
                  "--disable-blink-features=AutomationControlled"],
            ignore_default_args=["--enable-automation"])
        page = ctx.pages[0] if ctx.pages else ctx.new_page()
        # 先落同源页再注入，否则 localStorage 写不进去
        page.goto(CB + "/home/", wait_until="domcontentloaded", timeout=30000)
        page.wait_for_timeout(600)
        ctx.add_cookies(cookies)
        page.evaluate("(items) => { for (const it of items) localStorage.setItem(it.name, it.value); }", ls)
        # 顺手看一下控制台接口对这份 jar 的态度（仅记录，不影响后续）
        try:
            st = page.evaluate(
                "async () => (await fetch('/console/login/type',{credentials:'include'})).status")
        except Exception:
            st = None
        print(f"== /console/login/type = {st}（仅记录）")

        page.goto(url, wait_until="domcontentloaded", timeout=30000)
        print(f"== 已打开授权页，观察 {args.wait}s…")

        end = time.time() + args.wait
        last = ""
        seen = {"card": False, "qr": False, "done": False}
        while time.time() < end:
            try:
                txt = page.evaluate("(document.body.innerText||'').replace(/\\s+/g,' ')")
            except Exception:
                txt = ""
            if txt and txt != last:
                last = txt
                if "选择登录账号" in txt:
                    seen["card"] = True
                if "扫码" in txt:
                    seen["qr"] = True
                if "登录成功" in txt:
                    seen["done"] = True
            page.wait_for_timeout(1500)

        print("\n== 观察结果 ==")
        print(f"  账号卡（选择登录账号）: {'有' if seen['card'] else '无'}")
        print(f"  扫码提示:             {'有' if seen['qr'] else '无'}")
        print(f"  登录成功文案:         {'有' if seen['done'] else '无'}")
        print(f"  最终页面文字: {last[:220]}")
        return 0
    finally:
        try:
            if ctx is not None:
                ctx.close()
        except Exception:
            pass
        try:
            pw.stop()
        except Exception:
            pass


if __name__ == "__main__":
    sys.exit(main())
