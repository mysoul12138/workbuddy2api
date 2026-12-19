#!/usr/bin/env python3
"""wb-reauth.py — 用已采到的 jar 零扫码完成一次「账号卡授权」，续期兜底登录态。

两种情况都必须正确处理（保守化）：
  A. 授权页出现「选择登录账号」卡片 → 必须点中卡片本体，再等「登录成功」
  B. 授权页直接「登录成功」（无卡片）  → 不再点击，直接 poll
  其它任何情况（只有扫码入口 / 点了没反应 / 超时）→ 停手，不写任何文件

顺序固定，任一步不满足就退：
  1. jar（cookie + localStorage）注入全新 profile
  2. 校验 /console/login/type == 200，否则退
  3. 开 CLI 授权链接，轮询等「账号卡 / 登录成功」
  4. 有卡 → 真鼠标点 oneid-list-selector-item.is-clickable → 再轮询等「登录成功」
  5. poll 拿 token，uid 必须与目标一致（串号保护）
  6. 备份并写 auths + 重导 jar（cookie 滚到 now+7d）

用法：
  scripts/wb-reauth.py --uid d9ed70fa
  scripts/wb-reauth.py --uid d9ed70fa --dry-run   # 只判断「有卡/无卡」就停，不点不写
  scripts/wb-reauth.py --uid d9ed70fa --headed    # 默认即有头（保留此参数兼容旧调用）
  scripts/wb-reauth.py --uid d9ed70fa --headless  # 仅排查用（无头会被服务端判异常返回 401）
  scripts/wb-reauth.py --uid d9ed70fa --wait 180  # 等卡/等成功的最长秒数

代价：每跑一次会给该号多造一条 CLI 会话。只对需要续期/已掉的号跑。
"""
import argparse
import fcntl
import glob
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
from datetime import datetime, timezone

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
AUTH_DIR = os.path.join(REPO, "auths")
JAR_DIR = os.path.join(REPO, "accounts")
SESS_ROOT = os.path.expanduser("~/.wb-sessions")
LOGIN_BIN = os.path.join(REPO, ".build", "login")
CB = "https://www.codebuddy.cn"
LOCK_PATH = os.path.join(tempfile.gettempdir(), "wb2api-login-state.lock")

# 结构化退出码：调用方（svc-console）按退出码 + RESULT_JSON 决定退避/锁定策略
EXIT_OK = 0
EXIT_FAIL = 1
EXIT_NO_JAR = 2
EXIT_BUSY = 3
EXIT_JAR_EXPIRED = 4
EXIT_MISMATCH = 5


def emit_result(**payload):
    print("RESULT_JSON: " + json.dumps(payload, ensure_ascii=False), flush=True)


def die(msg, code=EXIT_FAIL, reason="failed", uid=""):
    print(f"✗ {msg}", flush=True)
    emit_result(ok=False, code=reason, exit_code=code, uid=uid, error=msg)
    sys.exit(code)


def ok(msg):
    print(f"✓ {msg}", flush=True)


def info(msg):
    print(f"  {msg}", flush=True)


# ---------------------------------------------------------------- auths

def find_auth(uid8):
    for p in glob.glob(os.path.join(AUTH_DIR, "workbuddy-*.json")):
        try:
            d = json.load(open(p, encoding="utf-8"))
        except Exception:
            continue
        if (d.get("account", {}).get("uid") or "").startswith(uid8):
            d["_path"] = p
            return d
    return None


def write_auth(tok):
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
            "refreshExpiresAt": exp + 2 * 86400,
            "refreshToken": tok["refresh_token"],
        },
    }
    if os.path.exists(path):
        bak = f"{path}.bak-{time.strftime('%Y%m%d-%H%M%S')}"
        shutil.copy2(path, bak)
        info(f"旧凭证已备份 → {os.path.basename(bak)}")
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(doc, f, ensure_ascii=False, indent=2)
    os.replace(tmp, path)
    os.chmod(path, 0o600)
    return path


# ---------------------------------------------------------------- jar

def pick_jar(uid8, explicit=None):
    """优先用最新一份带 cookie + localStorage 的 jar。"""
    if explicit:
        p = explicit if os.path.isabs(explicit) else os.path.join(REPO, explicit)
        if not os.path.exists(p):
            die(f"jar 不存在: {p}")
        return p
    cands = sorted(glob.glob(os.path.join(JAR_DIR, f"{uid8}*.jar")),
                   key=lambda x: os.path.getmtime(x), reverse=True)
    usable = []
    for p in cands:
        try:
            d = json.load(open(p, encoding="utf-8"))
        except Exception:
            continue
        ls = sum(len(o.get("localStorage") or []) for o in d.get("origins") or [])
        if d.get("cookies") and ls:
            usable.append(p)
    if not usable:
        if cands:
            die(f"找到 {len(cands)} 份 jar，但都没有「cookie + localStorage」，不能用于零扫码授权；"
                f"用 login_helper.py 重新采一次", code=EXIT_NO_JAR, reason="no_jar", uid=uid8)
        die(f"没找到 accounts/{uid8}*.jar；这个号还没采过 jar，需要先扫码一次",
            code=EXIT_NO_JAR, reason="no_jar", uid=uid8)
    return usable[0]


def jar_payload(path):
    d = json.load(open(path, encoding="utf-8"))
    cookies = d.get("cookies") or []
    ls = []
    for o in d.get("origins") or []:
        if "codebuddy.cn" in (o.get("origin") or ""):
            ls.extend(o.get("localStorage") or [])
    if not ls and (d.get("origins") or []):
        ls = d["origins"][0].get("localStorage") or []
    return cookies, ls


def sess_expiry_info(ctx):
    """返回 (Unix 秒或 0, 可读字符串)。"""
    for c in ctx.cookies():
        if c["name"] == "session" and c.get("domain", "").endswith("codebuddy.cn"):
            e = float(c.get("expires") or 0)
            if e > 0:
                txt = datetime.fromtimestamp(e, tz=timezone.utc).astimezone().strftime("%m-%d %H:%M:%S")
                return int(e), txt
    return 0, "缺失"


def sess_expiry(ctx):
    return sess_expiry_info(ctx)[1]


def archive_old_jars(uid8, keep_path):
    """重登成功后把同 uid8 的旧 jar 移进 accounts/_archive/（不删文件）。"""
    keep_abs = os.path.abspath(keep_path)
    arch_dir = os.path.join(JAR_DIR, "_archive")
    moved = []
    for p in glob.glob(os.path.join(JAR_DIR, f"{uid8}*.jar")):
        if os.path.abspath(p) == keep_abs:
            continue
        os.makedirs(arch_dir, exist_ok=True)
        dst = os.path.join(arch_dir, os.path.basename(p))
        if os.path.exists(dst):
            dst = os.path.join(arch_dir, f"{os.path.basename(p)}.{int(time.time())}")
        shutil.move(p, dst)
        moved.append(os.path.basename(p))
    if moved:
        info(f"旧 jar 已归档 → accounts/_archive/（{len(moved)} 份）")


def acquire_login_lock(wait_s=10):
    """串行锁：cmd/login 的 state 文件是全局路径，并发会互相踩掉。"""
    fh = open(LOCK_PATH, "a+", encoding="utf-8")
    deadline = time.time() + wait_s
    while True:
        try:
            fcntl.flock(fh.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
            fh.seek(0)
            fh.truncate()
            fh.write(f"{os.getpid()}\n")
            fh.flush()
            return fh
        except BlockingIOError:
            if time.time() >= deadline:
                fh.close()
                return None
            time.sleep(0.5)


# ---------------------------------------------------------------- login

def run_login(*args, timeout=60):
    return subprocess.run([LOGIN_BIN, *args], cwd=REPO, capture_output=True,
                          text=True, input="y\n", timeout=timeout)


def get_auth_url():
    r = run_login("--realm=cn", "url")
    lines = [x for x in (r.stdout or "").strip().splitlines() if x.strip()]
    url = lines[-1] if lines else ""
    if not url.startswith("http"):
        die(f"拿授权地址失败: {((r.stderr or r.stdout) or '')[:200]}")
    return url


def poll_token(tries=20):
    for _ in range(tries):
        r = run_login("--realm=cn", "poll")
        out = (r.stdout or "").strip()
        if out.startswith("{"):
            try:
                return json.loads(out)
            except Exception:
                pass
        time.sleep(2)
    return None


# ---------------------------------------------------------------- 页面状态

def page_text(page):
    try:
        return page.evaluate("(document.body.innerText||'').replace(/\\s+/g,' ')") or ""
    except Exception:
        return ""


def wait_state(page, timeout_s):
    """轮询到「账号卡」或「登录成功」。

    返回 (state, text)：
      'card' — 出现「选择登录账号」，需要点
      'done' — 出现「登录成功」，无需点
      'timeout' — 超时，text 是最后页面文字（用来判断卡在哪）
    「扫码登录」不算状态变化——刚打开时本来就在扫码页。
    """
    end = time.time() + timeout_s
    last = ""
    while time.time() < end:
        last = page_text(page)
        if "登录成功" in last:
            return "done", last
        if "选择登录账号" in last:
            return "card", last
        page.wait_for_timeout(2000)
    return "timeout", last


def click_account_card(page):
    """点账号卡本体。

    三级保险，因为这颗卡在 oneid-switch-account 的 shadow DOM 里，且框架对事件来源敏感：
      1. Playwright locator.click()：自动穿透 shadow DOM、滚到视口、确认命中点没被遮挡；
      2. 退回 getBoundingClientRect 中心坐标的真实鼠标点击；
      3. 再补一发完整 pointer/mouse 事件序列（有些框架只认 pointerdown 起的链路）。
    返回坐标字典 = 点到了，None = 没找到元素。
    """
    # 诊断：卡片到底长什么样、谁才是真正的点击目标
    try:
        dump = page.evaluate("""(() => {
          const h = document.querySelector('oneid-switch-account');
          const r = (h && (h.shadowRoot || h)) || document;
          const it = r.querySelector('.oneid-list-selector-item.is-clickable');
          if (!it) return null;
          const kids = [...it.querySelectorAll('*')].slice(0, 10).map(e =>
            e.tagName + '[' + (e.className || '') + '] pe=' + getComputedStyle(e).pointerEvents);
          const b = it.getBoundingClientRect();
          const cx = b.x + b.width / 2, cy = b.y + b.height / 2;
          const top = document.elementFromPoint(cx, cy);
          return {
            outer: it.outerHTML.slice(0, 500),
            tag: it.tagName,
            role: it.getAttribute('role'),
            pointerEvents: getComputedStyle(it).pointerEvents,
            kids: kids,
            hasIframe: !!document.querySelector('iframe'),
            hitPoint: { x: Math.round(cx), y: Math.round(cy) },
            hitTop: top ? (top.tagName + '[' + (top.className || '').toString().slice(0, 50) + ']') : null,
            hitIsCardOrChild: top ? (top === it || it.contains(top)) : false,
            iframes: [...document.querySelectorAll('iframe')].map(f => {
              const r = f.getBoundingClientRect();
              return (f.src || '').slice(0, 90) + ' @' +
                Math.round(r.x) + ',' + Math.round(r.y) + ' ' +
                Math.round(r.width) + 'x' + Math.round(r.height);
            })
          };
        })()""")
        info("卡片诊断: " + json.dumps(dump, ensure_ascii=False)[:1200])
    except Exception as e:
        info(f"卡片诊断失败: {e!r}")

    try:
        loc = page.locator(".oneid-list-selector-item.is-clickable").first
        loc.wait_for(state="visible", timeout=8000)
        bb = loc.bounding_box() or {}
        info(
            f"账号卡(locator) @ ({bb.get('x', 0):.0f},{bb.get('y', 0):.0f}) "
            f"{bb.get('width', 0):.0f}x{bb.get('height', 0):.0f}"
        )
        loc.click(timeout=8000)
        return {
            "x": bb.get("x", 0),
            "y": bb.get("y", 0),
            "w": bb.get("width", 0),
            "h": bb.get("height", 0),
        }
    except Exception as e:
        info(f"locator 点击未成功（{e!r}），退回坐标点击")

    box = page.evaluate("""(() => {
      const h = document.querySelector('oneid-switch-account');
      const r = (h && (h.shadowRoot || h)) || document;
      const it = r.querySelector('.oneid-list-selector-item.is-clickable');
      if (!it) return null;
      const b = it.getBoundingClientRect();
      return {x: b.x + b.width/2, y: b.y + b.height/2, w: b.width, h: b.height};
    })()""")
    if not box:
        return None
    info(f"账号卡(坐标) @ ({box['x']:.0f},{box['y']:.0f}) {box['w']:.0f}x{box['h']:.0f}")
    page.mouse.click(box["x"], box["y"])
    # 补发完整事件序列：坐标点击若落在内层不可点节点上，框架会当没点到
    try:
        page.evaluate("""(() => {
          const h = document.querySelector('oneid-switch-account');
          const r = (h && (h.shadowRoot || h)) || document;
          const it = r.querySelector('.oneid-list-selector-item.is-clickable');
          if (!it) return;
          for (const t of ['pointerdown','mousedown','pointerup','mouseup','click']) {
            const Ev = t.startsWith('pointer') ? PointerEvent : MouseEvent;
            it.dispatchEvent(new Ev(t, {bubbles:true, cancelable:true, view:window}));
          }
        })()""")
    except Exception:
        pass
    return box


# ---------------------------------------------------------------- main

def clear_proxy_env():
    """清掉代理环境变量：本机代理会让本地回调/国内接口偶发 502。"""
    for k in ("http_proxy", "https_proxy", "all_proxy",
              "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"):
        os.environ.pop(k, None)


def main():
    clear_proxy_env()
    ap = argparse.ArgumentParser()
    ap.add_argument("--uid", required=True, help="uid 前 8 位")
    ap.add_argument("--jar", default=None)
    ap.add_argument("--dry-run", action="store_true", help="只判断有卡/无卡，不点击、不写文件")
    ap.add_argument("--headed", action="store_true", help="默认即有头；保留参数兼容旧调用")
    ap.add_argument("--headless", action="store_true", help="仅排查用：无头会被服务端判异常返回 401")
    ap.add_argument("--wait", type=int, default=90, help="等账号卡/登录成功的最长秒数")
    args = ap.parse_args()

    au = find_auth(args.uid)
    if not au:
        die(f"auths 里没有 uid={args.uid} 的账号", uid=args.uid)
    uid_full = au["account"]["uid"]
    nickname = au["account"].get("nickname") or "(未知)"
    print(f"== 目标: {nickname} {uid_full[:8]}", flush=True)

    jar = pick_jar(args.uid, args.jar)
    cookies, ls = jar_payload(jar)
    info(f"jar: {os.path.basename(jar)} cookies={len(cookies)} localStorage={len(ls)}")

    # 拿串行锁：避免与并发重登或手动登录踩同一个 wb2api-login-state.json
    lock_fh = acquire_login_lock(wait_s=5)
    if lock_fh is None:
        die("另一个登录/重登流程正在进行，跳过本次", code=EXIT_BUSY, reason="busy", uid=args.uid)

    from playwright.sync_api import sync_playwright

    # 每次续期使用一次性干净临时 profile，退出即清理，避免复用旧目录带入残留状态
    os.makedirs(SESS_ROOT, exist_ok=True)
    prof = tempfile.mkdtemp(prefix=f"_reauth-{args.uid}-", dir=SESS_ROOT)
    info(f"profile: {os.path.basename(prof)}（一次性干净目录）")

    url = get_auth_url()
    info(f"授权地址: {url[:78]}…")

    pw = sync_playwright().start()
    ctx = None
    try:
        ctx = pw.chromium.launch_persistent_context(
            user_data_dir=prof, headless=args.headless, no_viewport=True,
            args=["--window-size=1512,1000", "--window-position=80,60",
                  "--disable-blink-features=AutomationControlled"],
            ignore_default_args=["--enable-automation"])
        page = ctx.pages[0] if ctx.pages else ctx.new_page()
        # 1) 注入 jar（cookie + localStorage 缺一不可）
        page.goto(CB + "/home/", wait_until="domcontentloaded", timeout=30000)
        page.wait_for_timeout(800)
        ctx.add_cookies(cookies)
        page.evaluate("(items) => { for (const it of items) localStorage.setItem(it.name, it.value); }", ls)
        page.goto(CB + "/home/", wait_until="domcontentloaded", timeout=30000)
        page.wait_for_timeout(2500)

        # 2) 放行条件：控制台认这份会话
        st = page.evaluate("async () => (await fetch('/console/login/type',{credentials:'include'})).status")
        if st != 200:
            die(f"/console/login/type = {st}（jar 已失效，需要重新扫码采一份）；session 到期 {sess_expiry(ctx)}",
                code=EXIT_JAR_EXPIRED, reason="jar_expired", uid=args.uid)
        ok(f"login/type = 200；jar session 到期 {sess_expiry(ctx)}")

        # 3) 开授权页，等两种正向信号之一
        page.goto(url, wait_until="domcontentloaded", timeout=30000)
        state, txt = wait_state(page, args.wait)
        info(f"页面状态: {state}")
        if state == "timeout":
            die(f"等了 {args.wait}s 既没出账号卡也没出现「登录成功」。页面停在：{txt[:160]}",
                code=EXIT_FAIL, reason="timeout", uid=args.uid)

        if args.dry_run:
            ok(f"dry-run：检测到 {state}，未点击、未写文件")
            emit_result(ok=True, code="dry_run", state=state, uid=uid_full, nickname=nickname)
            return 0

        # 4) A 情况：有卡 → 点，然后以 CLI 侧 poll 为成功判据
        #    不能等页面文字「登录成功」：点击后是跳转带 code 回本地，页面可能白屏、
        #    也可能在跳转前短暂保留「选择登录账号」，按文字判会当场误判失败。
        tok = None
        if state == "card":
            if not click_account_card(page):
                die("页面显示有账号卡，但没找到 .oneid-list-selector-item.is-clickable",
                    code=EXIT_FAIL, reason="card_missing", uid=args.uid)
            info("已点击账号卡，等回调（以 poll 拿到 token 为准）")
            page.wait_for_timeout(2500)
            tok = poll_token(tries=8)
            if not tok:
                st2, t2 = wait_state(page, 10)
                die(f"点击后 poll 没拿到 token（页面状态 {st2}）：{t2[:160]}",
                    code=EXIT_FAIL, reason="poll_failed", uid=args.uid)
            ok("点击账号卡 → poll 拿到 token")
        else:
            # B 情况：无卡直接成功，不做任何点击
            ok("无账号卡，页面直接「登录成功」")

        # 5) poll + 串号保护
        if tok is None:
            tok = poll_token()
        if not tok:
            die("poll 没拿到 token", code=EXIT_FAIL, reason="poll_failed", uid=args.uid)
        got = tok.get("uid") or ""
        if not got.startswith(args.uid):
            die(f"串号：poll 回来 {got[:8]} ≠ 目标 {args.uid}（未写任何文件）",
                code=EXIT_MISMATCH, reason="mismatch", uid=args.uid)
        ok(f"token 到手 {tok.get('nickname') or nickname} {got[:8]} "
           f"expires_in={tok.get('expires_in')} domain={tok.get('domain')}")

        new_exp_ts, new_exp = sess_expiry_info(ctx)
        info(f"授权后 session 到期 {new_exp}")

        # 6) 落盘：先 jar 再 auths，成功后归档同 uid8 旧 jar（避免多份并存）
        new_jar = os.path.join(JAR_DIR, f"{args.uid}-reauth-{time.strftime('%Y%m%d-%H%M%S')}.jar")
        ctx.storage_state(path=new_jar)
        os.chmod(new_jar, 0o600)
        ok(f"新 jar → accounts/{os.path.basename(new_jar)}")
        path = write_auth(tok)
        ok(f"auths 已更新 → {os.path.basename(path)}")
        archive_old_jars(args.uid, new_jar)
        token_exp_ts = int(time.time()) + int(tok.get("expires_in") or 0)
        emit_result(
            ok=True, code="ok", uid=got, nickname=tok.get("nickname") or nickname,
            jar=os.path.basename(new_jar), auth_file=os.path.basename(path),
            session_expires_at=new_exp_ts, session_expires_text=new_exp,
            token_expires_at=token_exp_ts,
        )
        print("== DONE", flush=True)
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
        try:
            shutil.rmtree(prof, ignore_errors=True)
        except Exception:
            pass
        try:
            lock_fh.close()
        except Exception:
            pass


if __name__ == "__main__":
    sys.exit(main())
