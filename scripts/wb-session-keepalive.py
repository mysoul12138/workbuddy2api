#!/usr/bin/env python3
"""wb-session-keepalive.py — 只加载页面保活 jar 的登录态（不点账号卡、不做授权）。

原理（2026-12-10 实测）：服务端 session 是**滑动过期**，普通页面访问就会下发新 cookie，
expires 被推到 now+7d。所以保活只需要「拿 jar 打开一次首页」，再把新 cookie 导回 jar。

与 wb-reauth.py 的区别：
  - reauth：点账号卡 → 真授权 → poll 拿新 token（会多造一条 CLI 会话）
  - 本脚本：只加载页面 → 刷新 session cookie（不产生新会话），代价极小

用法：
  python3 scripts/wb-session-keepalive.py --uid 45036ccc
  python3 scripts/wb-session-keepalive.py --jar accounts/xxx.jar --dry-run

退出码：0=已续期并回写（或 dry-run 显示会续）/ 1=没有续期 / 2=参数或文件问题
"""
import argparse
import glob
import json
import os
import shutil
import sys
import time

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
ACCOUNTS = os.path.join(REPO, "accounts")
SESS = os.path.expanduser("~/.wb-sessions")
CB = "https://www.codebuddy.cn"


def pick_jar(uid=None, jar=None):
    """按 uid 取最新一份 jar；或直接用指定路径。"""
    if jar:
        return jar if os.path.isabs(jar) else os.path.join(REPO, jar)
    if not uid:
        return None
    cands = sorted(
        glob.glob(os.path.join(ACCOUNTS, f"{uid}*.jar")),
        key=os.path.getmtime,
        reverse=True,
    )
    return cands[0] if cands else None


def fmt(ts):
    if not ts or ts < 0:
        return "会话级(无到期)"
    return time.strftime("%m-%d %H:%M:%S", time.localtime(ts))


def main():
    ap = argparse.ArgumentParser(description="加载页面保活 jar 登录态")
    ap.add_argument("--uid", help="账号 uid 前 8 位")
    ap.add_argument("--jar", help="直接指定 jar 路径")
    ap.add_argument("--dry-run", action="store_true", help="只看会不会续期，不回写文件")
    ap.add_argument(
        "--headless",
        action="store_true",
        help="无头模式。**默认有头**：实测同一份 jar 在无头下会被服务端判成异常，"
        "登录当场采的 11 个 cookie 加载两次后掉到 9 个，login/type 也从 200 变 401",
    )
    ap.add_argument("--timeout", type=int, default=30, help="页面加载超时秒数")
    args = ap.parse_args()

    jar = pick_jar(args.uid, args.jar)
    if not jar or not os.path.exists(jar):
        print(f"✗ 找不到 jar（uid={args.uid} jar={args.jar}）", flush=True)
        return 2

    doc = json.load(open(jar, encoding="utf-8"))
    raw_cookies = doc.get("cookies") or []
    # playwright 的 add_cookies 不接受下划线开头的私有字段
    cookies = [{k: v for k, v in c.items() if not k.startswith("_")} for c in raw_cookies]
    ls = [i for o in (doc.get("origins") or []) for i in (o.get("localStorage") or [])]
    before = {c["name"]: c.get("expires") for c in raw_cookies
              if c.get("name") in ("session", "session_2")}

    print(f"== jar: {os.path.basename(jar)}  cookies={len(cookies)}  localStorage={len(ls)}", flush=True)
    for k, v in before.items():
        print(f"   {k} 原到期 {fmt(v)}", flush=True)
    if not before:
        print("✗ jar 里没有 session cookie，这份不是有效登录态", flush=True)
        return 2

    from playwright.sync_api import sync_playwright

    prof = os.path.join(SESS, "_keepalive")
    os.makedirs(prof, exist_ok=True)

    pw = sync_playwright().start()
    ctx = None
    try:
        ctx = pw.chromium.launch_persistent_context(
            user_data_dir=prof,
            headless=args.headless,
            no_viewport=True,
            args=["--disable-blink-features=AutomationControlled"],
            ignore_default_args=["--enable-automation"],
        )
        page = ctx.pages[0] if ctx.pages else ctx.new_page()
        # 先落地一次同源页面，才能写 localStorage（cookie 必须带 domain/path 才生效）
        page.goto(CB + "/home/", wait_until="domcontentloaded", timeout=args.timeout * 1000)
        ctx.add_cookies(cookies)
        page.evaluate(
            "(items) => { for (const it of items) localStorage.setItem(it.name, it.value); }",
            ls,
        )
        page.goto(CB + "/home/", wait_until="domcontentloaded", timeout=args.timeout * 1000)
        page.wait_for_timeout(4000)

        after = {c["name"]: c.get("expires") for c in ctx.cookies()
                 if c.get("name") in ("session", "session_2")}

        # 先判会话是否还有效：没续期有两种可能，必须分开
        try:
            st = page.evaluate(
                "async () => (await fetch('/console/login/type',{credentials:'include'})).status"
            )
        except Exception:
            st = None

        renewed = False
        print("== 加载首页后", flush=True)
        for k in ("session", "session_2"):
            b, a = before.get(k), after.get(k)
            delta = (a - b) if (a and b and a > 0 and b > 0) else 0
            if delta > 1:
                renewed = True
            print(f"   {k}: {fmt(b)} → {fmt(a)}"
                  + (f"  (+{delta / 3600:.2f}h)" if delta > 1 else "  (未变)"), flush=True)

        try:
            who = page.evaluate(
                "(document.body.innerText||'').match(/ID:\\s*([0-9a-f-]{8})/i)?.[1] || ''"
            )
        except Exception:
            who = ""
        if who:
            print(f"   页面识别到账号前缀: {who}", flush=True)

        print(f"   login/type = {st}", flush=True)

        if args.dry_run:
            verdict = (
                "会续期"
                if renewed
                else ("会话有效但不续期" if st == 200 else f"会话已失效（{st}）")
            )
            print(f"--dry-run：{verdict}；未回写文件", flush=True)
            return 0 if renewed else 1

        # 真跑：**总是导出**，不只在「检测到续期」时才写。
        # 因为加载页面还会让服务端下发运行时 cookie（_pre_auth_session / login_risk_state /
        # tgw_l7_route 这类），只在续期时导出会把补齐的 cookie 丢掉——jar 就永远缺附属项，
        # 下次加载照样 401。实测：登录当场采的 11 个 cookie，加载后能补齐到 17 个。
        tmp = jar + ".tmp"
        ctx.storage_state(path=tmp)
        bak = f"{jar}.bak-{time.strftime('%Y%m%d-%H%M%S')}"
        shutil.copy2(jar, bak)
        os.replace(tmp, jar)
        os.chmod(jar, 0o600)

        # 导出后复核：cookie 数应该变多（补齐），login/type 应该 200
        after_doc = json.load(open(jar, encoding="utf-8"))
        n_after = len(after_doc.get("cookies") or [])
        print(
            f"✓ 已导出回写 {os.path.basename(jar)}：cookies {len(cookies)} → {n_after}"
            f"（续期={'是' if renewed else '否'}；旧版备份 {os.path.basename(bak)}）",
            flush=True,
        )
        if st != 200:
            # 只作参考，不作失败判据：实测 8ac5d45d-add 这份 jar 的 login/type=401，
            # 但授权页完全可用（能出账号卡、点下去能登录成功）。它只影响「控制台接口」，
            # 不影响「授权面」——而我们用 jar 的目的正是授权/续期。
            print(f"   注：login/type={st}（只影响控制台接口，不影响授权页，不作判据）", flush=True)
        return 0 if renewed else 1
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
