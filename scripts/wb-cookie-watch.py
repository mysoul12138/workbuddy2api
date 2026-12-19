#!/usr/bin/env python3
"""Cookie 保活观测：只读，不导航，不触发 SPA。

每个 tick：
  1. 用 headless 打开目标 profile（不导航），导出 storage_state → jar
  2. 用纯 HTTP 带 cookie 打 /console/login/type 和 /home/
  3. 记录：时间、status、cookie 条数、各 cookie 的到期时间
产物：data/cookie-watch.jsonl（一行一个样本）

用法：
  .venv-login/bin/python scripts/wb-cookie-watch.py --uid 45036ccc
"""
import argparse
import json
import os
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
PROFILE_ROOT = os.path.expanduser("~/.wb-sessions")
OUT = os.path.join(REPO, "data", "cookie-watch.jsonl")
UA = ("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 "
      "(KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36")


def fmt_ts(v):
    if not v:
        return None
    return datetime.fromtimestamp(v, tz=timezone.utc).astimezone().strftime("%Y-%m-%d %H:%M:%S")


def export_jar(profile_dir, jar_path):
    from playwright.sync_api import sync_playwright
    with sync_playwright() as pw:
        ctx = pw.chromium.launch_persistent_context(
            user_data_dir=profile_dir, headless=True, no_viewport=True,
            args=["--window-size=1200,900"])
        ctx.storage_state(path=jar_path)
        ctx.close()
    os.chmod(jar_path, 0o600)
    return json.load(open(jar_path, encoding="utf-8"))["cookies"]


def probe(path, cookie_hdr):
    url = "https://www.codebuddy.cn" + path
    req = urllib.request.Request(url, headers={
        "Cookie": cookie_hdr, "User-Agent": UA,
        "Accept": "application/json, text/html;q=0.9"})
    try:
        with urllib.request.urlopen(req, timeout=20) as r:
            return r.status, r.read()[:100].decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        return e.code, e.read()[:100].decode("utf-8", "replace")
    except Exception as e:
        return -1, type(e).__name__


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--uid", required=True)
    ap.add_argument("--suffix", default="-watch", help="profile 目录后缀，默认 -watch")
    args = ap.parse_args()

    profile_dir = os.path.join(PROFILE_ROOT, args.uid + args.suffix)
    if not os.path.isdir(profile_dir):
        print(f"profile 不存在: {profile_dir}")
        raise SystemExit(2)

    jar_dir = os.path.join(REPO, "accounts")
    os.makedirs(jar_dir, exist_ok=True)
    jar = os.path.join(jar_dir, f"{args.uid}{args.suffix}.jar")

    cookies = export_jar(profile_dir, jar)
    cb = [c for c in cookies if "codebuddy" in c["domain"]]
    cookie_hdr = "; ".join(f"{c['name']}={c['value']}" for c in cb)

    st_type, body_type = probe("/console/login/type", cookie_hdr)
    st_home, _ = probe("/home/", cookie_hdr)

    sample = {
        "t": datetime.now().astimezone().strftime("%Y-%m-%d %H:%M:%S"),
        "uid": args.uid,
        "console_login_type": st_type,
        "home": st_home,
        "cookie_count": len(cookies),
        "alive": st_type == 200,
        "cookies": [{"name": c["name"], "domain": c["domain"],
                     "expires": fmt_ts(c.get("expires"))} for c in cb],
        "body": body_type[:60],
    }
    with open(OUT, "a", encoding="utf-8") as f:
        f.write(json.dumps(sample, ensure_ascii=False) + "\n")
    print(json.dumps({k: sample[k] for k in ("t", "console_login_type", "home",
                                             "cookie_count", "alive")}, ensure_ascii=False))


if __name__ == "__main__":
    main()
