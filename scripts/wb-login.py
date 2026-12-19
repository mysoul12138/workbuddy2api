#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""一号一身份的登录器（Playwright 持久化上下文）。

为什么不复用 ego 的 profile
--------------------------
ego 的 profile 是「按导入顺序编号」的，谁是谁要靠记忆；一旦在错误的 profile 里
发了个会 401 的请求，站点的 SPA 会当成会话过期，把登录态整个清掉（实测踩过，
一次弄坏两个 profile）。这里改成**一个账号一个 user-data-dir**，目录名就是 uid，
天然隔离，不存在「拿错 profile」这件事。

产物
----
  ~/.wb-sessions/<uid>/        浏览器身份（cookie / localStorage 都在这）
  accounts/<uid>.jar           标准 storage_state（cookies + origins），可迁移可备份
  auths/workbuddy-<uid>.json   网关用的凭证（旧文件自动备份 .bak-<时间戳>）

用法
----
  ./scripts/wb-login.py login <uid8>            # 给已有账号重新授权
  ./scripts/wb-login.py login --new             # 登一个全新的号（登录后自动识别 uid）
  ./scripts/wb-login.py open <uid8>             # 只打开该号的浏览器（不发授权请求）
  ./scripts/wb-login.py jar <uid8>              # 把当前浏览器的登录态导出成 jar

流程（login）
-------------
  1. `login --realm=cn url` 拿授权地址
  2. 起该号的持久化上下文，打开授权地址（头显）
  3. 你点「上次登录」或扫码；脚本每 2 秒看一次页面（本地，不出网）
  4. 判定授权完成后跑一次 `login poll` 取 token
  5. 写 auths（旧的先备份）+ 导出 jar，关浏览器
"""
from __future__ import annotations

import argparse
import glob
import json
import os
import shutil
import subprocess
import sys
import time

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SESS_ROOT = os.path.expanduser("~/.wb-sessions")
JAR_DIR = os.path.join(REPO, "accounts")
AUTH_DIR = os.path.join(REPO, "auths")
LOGIN_BIN = os.path.join(REPO, ".build", "login")


def die(msg: str, code: int = 1):
    print(f"✗ {msg}", file=sys.stderr)
    sys.exit(code)


def find_auth(uid8: str) -> dict | None:
    for p in glob.glob(os.path.join(AUTH_DIR, "workbuddy-*.json")):
        try:
            d = json.load(open(p, encoding="utf-8"))
        except Exception:
            continue
        if (d.get("account", {}).get("uid") or "").startswith(uid8):
            d["_path"] = p
            return d
    return None


def run_login(*args: str, timeout: int = 40) -> subprocess.CompletedProcess:
    return subprocess.run([LOGIN_BIN, *args], cwd=REPO, capture_output=True,
                          text=True, input="y\n", timeout=timeout)


def get_auth_url(realm: str = "cn") -> str:
    r = run_login(f"--realm={realm}", "url")
    url = (r.stdout or "").strip().splitlines()[-1].strip()
    if not url.startswith("http"):
        die(f"拿授权地址失败: {(r.stderr or r.stdout or '')[:200]}")
    return url


def poll_once(realm: str = "cn") -> dict | None:
    """poll 一次；未完成登录时上游返回 waiting，这里回 None。"""
    r = run_login(f"--realm={realm}", "poll")
    out = (r.stdout or "").strip()
    if not out.startswith("{"):
        return None
    try:
        return json.loads(out)
    except Exception:
        return None


def write_auth(tok: dict) -> str:
    uid = tok["uid"]
    path = os.path.join(AUTH_DIR, f"workbuddy-{uid}.json")
    now = int(time.time())
    exp = now + int(tok.get("expires_in") or 0)
    doc = {
        "account": {
            "enterpriseId": tok.get("enterprise_id") or "",
            "nickname": tok.get("nickname") or "",
            "uid": uid,
        },
        "auth": {
            "accessToken": tok["access_token"],
            "domain": tok.get("domain") or "www.codebuddy.cn",
            "expiresAt": exp,
            "lastRefreshAt": now,
            "realm": tok.get("realm") or "cn",
            "refreshExpiresAt": exp + 2 * 86400,   # RT 比 AT 晚两天（实测 28d vs 30d）
            "refreshToken": tok["refresh_token"],
        },
    }
    if os.path.exists(path):
        bak = f"{path}.bak-{time.strftime('%Y%m%d-%H%M%S')}"
        shutil.copy2(path, bak)
        print(f"  旧凭证已备份 → {os.path.basename(bak)}")
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(doc, f, ensure_ascii=False, indent=2)
    os.replace(tmp, path)
    os.chmod(path, 0o600)
    return path


def open_context(uid_key: str, headless: bool = False):
    from playwright.sync_api import sync_playwright
    data_dir = os.path.join(SESS_ROOT, uid_key)
    os.makedirs(data_dir, exist_ok=True)
    pw = sync_playwright().start()
    ctx = pw.chromium.launch_persistent_context(
        user_data_dir=data_dir,
        headless=headless,
        # 不用固定 viewport：固定值会让窗口内容被裁（实测二维码显示不全）。
        # 改成「窗口多大就用多大」，再给一个足够大的初始窗口。
        no_viewport=True,
        args=[
            "--disable-blink-features=AutomationControlled",
            "--window-size=1512,1000",
            "--window-position=80,60",
        ],
    )
    return pw, ctx, data_dir


def page_logged_in(page) -> str | None:
    """返回页面上的账号标识（已登录时）。找不到返回 None。只读 DOM，不发请求。"""
    try:
        txt = page.evaluate("(document.body && document.body.innerText || '')")
    except Exception:
        return None
    if "退出登录" in txt:
        return "已登录"
    return None


def cmd_login(args) -> int:
    from playwright.sync_api import TimeoutError as PWTimeout

    uid8 = None if args.new else args.uid
    realm = args.realm
    existing = find_auth(uid8) if uid8 else None
    key = uid8 if uid8 else "new"
    if existing:
        key = existing["account"]["uid"]
        print(f"账号: {existing['account'].get('nickname')}  uid={key[:8]}")

    url = get_auth_url(realm)
    print(f"授权地址: {url}\n")

    pw, ctx, data_dir = open_context(key)
    page = ctx.pages[0] if ctx.pages else ctx.new_page()
    try:
        try:
            page.goto(url, wait_until="domcontentloaded", timeout=30000)
        except PWTimeout:
            pass
        print("浏览器已打开。请完成授权（点「上次登录」的账号，或扫码）。")
        print("完成后再等几秒，脚本自动检测；也可以在终端按回车手动触发。\n")

        tok = None
        deadline = time.time() + args.timeout
        marked = False
        while time.time() < deadline:
            try:
                page.wait_for_timeout(2000)
            except Exception:
                pass
            state = page_logged_in(page)
            if state and not marked:
                marked = True
                print("检测到页面已登录，开始收取 token…")
            if marked or state:
                tok = poll_once(realm)
                if tok:
                    break
            try:
                # 没登录也能先试一次，拿到 token 说明授权已完成
                if not marked and int(time.time()) % 10 < 2:
                    t = poll_once(realm)
                    if t:
                        tok = t
                        break
            except Exception:
                pass
        if tok is None:
            try:
                input("轮询超时，若你已授权请按回车再收一次（否则 Ctrl-C 退出）: ")
            except EOFError:
                pass
            tok = poll_once(realm)
        if tok is None:
            die("没拿到 token：确认授权是否真的完成（页面是否显示已登录）", 3)
        assert tok is not None

        print(f"\n拿到 token：账号 {tok.get('nickname')}  uid={tok['uid'][:8]}")
        if args.no_write:
            print("  --no-write：跳过写 auths")
            old = find_auth(tok["uid"][:8])
            if old:
                want = {"account": {"enterpriseId", "nickname", "uid"},
                        "auth": {"accessToken", "domain", "expiresAt", "lastRefreshAt",
                                 "realm", "refreshExpiresAt", "refreshToken"}}
                have = {"account": set((old.get("account") or {}).keys()),
                        "auth": set((old.get("auth") or {}).keys())}
                print(f"  现有文件键: account={sorted(have['account'])}")
                print(f"              auth={sorted(have['auth'])}")
                print(f"  结构一致: {have == want}")
        else:
            path = write_auth(tok)
            print(f"  凭证已写入 {os.path.relpath(path, REPO)}")

        os.makedirs(JAR_DIR, exist_ok=True)
        jar = os.path.join(JAR_DIR, f"{tok['uid']}.jar")
        ctx.storage_state(path=jar)
        os.chmod(jar, 0o600)
        n = len(json.load(open(jar, encoding="utf-8")).get("cookies", []))
        print(f"  登录态已导出 {os.path.relpath(jar, REPO)}（{n} 条 cookie）")
        return 0
    finally:
        try:
            ctx.close()
        except Exception:
            pass
        try:
            pw.stop()
        except Exception:
            pass


def cmd_open(args) -> int:
    a = find_auth(args.uid)
    if not a:
        die(f"没有匹配 {args.uid} 的账号")
    key = a["account"]["uid"]
    pw, ctx, _ = open_context(key)
    page = ctx.pages[0] if ctx.pages else ctx.new_page()
    page.goto("https://www.codebuddy.cn/home/", wait_until="domcontentloaded")
    print(f"{a['account'].get('nickname')}: {page_logged_in(page) or '未登录'}")
    input("按回车关闭浏览器…")
    ctx.close()
    pw.stop()
    return 0


def cmd_jar(args) -> int:
    a = find_auth(args.uid)
    if not a:
        die(f"没有匹配 {args.uid} 的账号")
    key = a["account"]["uid"]
    pw, ctx, _ = open_context(key)
    os.makedirs(JAR_DIR, exist_ok=True)
    jar = os.path.join(JAR_DIR, f"{key}.jar")
    ctx.storage_state(path=jar)
    print(f"已导出 {os.path.relpath(jar, REPO)}")
    ctx.close()
    pw.stop()
    return 0


def main() -> int:
    ap = argparse.ArgumentParser(description="workbuddy 一号一身份登录器")
    sub = ap.add_subparsers(dest="cmd", required=True)

    p = sub.add_parser("login", help="授权/重新授权一个账号")
    p.add_argument("uid", nargs="?", default=None, help="uid 前 8 位（--new 时省略）")
    p.add_argument("--new", action="store_true", help="登一个全新的号")
    p.add_argument("--realm", default="cn", choices=["cn", "global"])
    p.add_argument("--timeout", type=int, default=300, help="等待授权的秒数")
    p.add_argument("--no-write", action="store_true", help="只取 token 和 jar，不写 auths")
    p.set_defaults(func=cmd_login)

    p = sub.add_parser("open", help="只打开该号浏览器看登录态")
    p.add_argument("uid")
    p.set_defaults(func=cmd_open)

    p = sub.add_parser("jar", help="导出该号登录态")
    p.add_argument("uid")
    p.set_defaults(func=cmd_jar)

    args = ap.parse_args()
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())
