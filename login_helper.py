"""WorkBuddy 添加账号：一次扫码同时产出「网关凭证 + 网页登录态 jar」。

为什么改：兜底方案（jar 零扫码续期）的前提是每个号都有一份 jar，
而原流程只产 auths、凭据活在系统默认浏览器里，采不到 jar。
现在国内版走 Playwright 专用 profile：扫码 → 授权 → poll 拿 token 写 auths
→ 同一时刻导出 storage_state 当 jar → profile 按 uid 落位，供 wb-reauth.py 复用。

设计要点：
- 不硬编码路径：全部从脚本自身目录推导。
- Playwright 缺环境时自动 re-exec 到 .venv-login/bin/python，不改 svc-console 配置。
- 国内版走新流程；国际版（workbuddy.ai）仍走原 CLI 流程（网页登录态未验证过）。
- 新流程任一步失败都回落原 CLI 流程，保证「添加账号」这个功能永远可用。
- 登录成功判定用页面文案「登录成功」+ poll 双确认，不靠固定睡眠。

用法：
  python3 login_helper.py            # 交互选版本，默认国内版新流程
  python3 login_helper.py cn         # 直接国内版
  python3 login_helper.py global     # 直接国际版（老流程）
  python3 login_helper.py cn --legacy  # 强制走老 CLI 流程
"""
import json
import os
import shutil
import subprocess
import traceback
import sys
import time
import urllib.request

BASE_DIR = os.path.dirname(os.path.abspath(__file__))
AUTH_DIR = os.path.join(BASE_DIR, "auths")
JAR_DIR = os.path.join(BASE_DIR, "accounts")
SESS_ROOT = os.path.expanduser("~/.wb-sessions")
VENV_PY = os.path.join(BASE_DIR, ".venv-login", "bin", "python")
CB = "https://www.codebuddy.cn"
SCAN_TIMEOUT = 600  # 用户扫码的最长等待（秒）
POLL_TIMEOUT = 60


def _find_login_bin():
    """login 二进制候选：仓库根 ./login(.exe) 优先，其次 .build/login(.exe)。"""
    for name in ("login", "login.exe",
                 os.path.join(".build", "login"), os.path.join(".build", "login.exe")):
        cand = os.path.join(BASE_DIR, name)
        if os.path.isfile(cand) and os.access(cand, os.X_OK):
            return cand
    return os.path.join(BASE_DIR, "login")


LOGIN_BIN = _find_login_bin()
os.makedirs(AUTH_DIR, exist_ok=True)
os.makedirs(JAR_DIR, exist_ok=True)
LOGFILE = os.path.join(BASE_DIR, "data", "login_helper.log")


def log(msg):
    """同时写 stdout（svc-console 会收集）和日志文件（卡住时唯一能事后追的东西）。"""
    line = f"[{time.strftime('%H:%M:%S')}] {msg}"
    print(line, flush=True)
    try:
        os.makedirs(os.path.dirname(LOGFILE), exist_ok=True)
        with open(LOGFILE, "a", encoding="utf-8") as f:
            f.write(line + "\n")
    except Exception:
        pass


# ---------------------------------------------------------------- 环境

def ensure_playwright(realm_hint="cn"):
    """确保当前解释器能 import playwright；不能就 re-exec 到 venv。

    注意：svc-console 启动时已经往 stdin 写过一次版本号（"1\n"/"2\n"），
    re-exec 出来的新进程**绝不能再读 stdin**——否则会卡死在那行已经没了的输入上。
    所以把 realm 当 argv 传过去（choose_realm 会优先认参数）。
    """
    try:
        import playwright.sync_api  # noqa: F401
        return True
    except Exception:
        pass
    if os.path.isfile(VENV_PY) and os.path.realpath(sys.executable) != os.path.realpath(VENV_PY):
        rest = [a for a in sys.argv[1:] if a not in ("cn", "global")]
        argv = [VENV_PY, os.path.abspath(__file__), realm_hint] + rest
        # execv 会替换进程、不 flush 缓冲区，这行必须显式 flush
        print(f"[env] 当前解释器没有 playwright，切换到 {VENV_PY}（版本随参数传递，不再读 stdin）",
              flush=True)
        os.execv(VENV_PY, argv)
    return False


# ---------------------------------------------------------------- 老流程

def run_login(*args, timeout=60):
    return subprocess.run([LOGIN_BIN, *args], cwd=BASE_DIR, capture_output=True,
                          text=True, encoding="utf-8", errors="replace", timeout=timeout)


def flow_legacy(realm):
    """原 CLI 流程：拿链接 → 用户在自己的浏览器扫码 → 回车 → poll。"""
    print("正在生成 [%s] 登录授权地址..." % realm)
    try:
        res = run_login(f"--realm={realm}", "url")
        auth_url = (res.stdout or "").strip().splitlines()[-1]
    except Exception as e:
        print(f"获取授权地址失败: {e}")
        print(f"  尝试的 login 二进制: {LOGIN_BIN}")
        return None

    print("\n请在浏览器中打开以下链接完成扫码登录：\n")
    print(f"  {auth_url}\n")
    try:
        import webbrowser
        webbrowser.open(auth_url)
        print("(已尝试在默认浏览器中自动打开该链接)")
    except Exception:
        pass

    try:
        input("\n扫码授权完成后，按回车键继续获取凭证: ")
    except EOFError:
        # svc-console 里可能没有可写 stdin：不再等人回车，直接尝试 poll
        print("(无交互终端，跳过回车，直接尝试 poll)")
    return poll_token(realm)


def poll_token(realm, tries=None):
    n = tries if tries else int(POLL_TIMEOUT / 2)
    for i in range(n):
        try:
            res = run_login(f"--realm={realm}", "poll")
            out = (res.stdout or "").strip()
            if out.startswith("{"):
                return json.loads(out)
        except Exception as e:
            print(f"  poll 第 {i+1} 次失败: {e}")
        time.sleep(2)
    return None


# ---------------------------------------------------------------- 新流程

def flow_cn_playwright():
    """国内版新流程：专用 profile 扫码 → 授权 → 采 jar + 写 auths。

    保守设计：任何一步失败都 return None，由 main 回落老流程（保证「添加账号」永远可用），
    并且全流程写 data/login_helper.log——卡住时这是唯一能事后定位的东西。
    """
    ts = time.strftime("%Y%m%d-%H%M%S")
    tmp_prof = os.path.join(SESS_ROOT, f"_newlogin-{ts}")
    os.makedirs(tmp_prof, exist_ok=True)
    jar_tmp = os.path.join(tmp_prof, "_capture.jar")

    log("新流程启动")
    try:
        res = run_login("--realm=cn", "url")
        auth_url = (res.stdout or "").strip().splitlines()[-1]
        if not auth_url.startswith("http"):
            raise RuntimeError(auth_url[:120])
    except Exception as e:
        log(f"获取授权地址失败: {e}")
        return None

    log(f"授权地址: {auth_url[:70]}")
    # ★ svc-console 只认「整行以 http 开头」的行抓 URL（integrations.rs spawn_line_reader），
    #   所以必须原样打印一条裸 URL 行，不能加前缀、不能截断。
    print(auth_url, flush=True)
    print(">>> 即将打开专用浏览器窗口，请在【那个窗口】里扫码（扫码发生在窗口里才采得到 jar）",
          flush=True)

    pw = None
    ctx = None
    try:
        from playwright.sync_api import sync_playwright

        log("启动 playwright…")
        pw = sync_playwright().start()
        log("playwright 已启动")
        ctx = pw.chromium.launch_persistent_context(
            user_data_dir=tmp_prof,
            headless=False,
            no_viewport=True,                       # 固定 viewport 会裁掉二维码
            args=["--window-size=1512,1000", "--window-position=80,60",
                  "--disable-blink-features=AutomationControlled"],
            ignore_default_args=["--enable-automation"])
        log(f"浏览器已启动，pages={len(ctx.pages)}")
        page = ctx.pages[0] if ctx.pages else ctx.new_page()
        page.goto(auth_url, wait_until="domcontentloaded", timeout=30000)
        log("授权页已加载")
        print("\n>>> 请在弹出的窗口里扫码登录（最多等 %d 秒）" % SCAN_TIMEOUT, flush=True)

        def read_all_text():
            """读所有页面：回调可能开新标签页，只看第一个会漏。"""
            parts = []
            for pg in ctx.pages:
                try:
                    parts.append(pg.evaluate("(document.body.innerText||'').replace(/\\s+/g,' ')"))
                except Exception:
                    pass
            return " || ".join(parts)

        clicked = False
        done = False
        tok = None
        ticks = max(1, int(SCAN_TIMEOUT / 2.5))
        for i in range(ticks):
            time.sleep(2.5)
            txt = read_all_text()
            if "登录成功" in txt:
                done = True
                break
            if "选择登录账号" in txt and not clicked:
                # 添加账号时脚本不代你选：新 profile 正常不会出卡，出卡说明有多个候选，
                # 点错就是加错号。提示人工点，脚本只负责检测「登录成功」。
                log("出现账号卡，等待人工点选")
                print(">>> 出现账号卡：请在窗口里手动点选要添加的那个账号（脚本不代选）",
                      flush=True)
                clicked = True
            elif not txt:
                log(f"第 {i+1}/{ticks} 次：读不到页面内容（可能正在跳转）")

        if not done:
            # 兜底：页面可能没被识别到（跳转中 / 新标签页 / 文案不同），直接问服务端
            log(f"{SCAN_TIMEOUT}s 内没检测到「登录成功」，先用 poll 探一下是否其实已完成")
            tok = poll_token("cn", tries=3)
            if tok and tok.get("uid"):
                done = True
                log("poll 已拿到 token —— 授权其实完成了（只是页面没被识别到）")
            else:
                log("poll 也拿不到，回落老流程")
                return None

        log("授权完成" + ("（出现过账号卡，人工选的）" if clicked else "（无需点击）"))

        # 采 jar：必须在关浏览器之前导，cookie + localStorage 都要
        ctx.storage_state(path=jar_tmp)
        d = json.load(open(jar_tmp, encoding="utf-8"))
        ls_n = sum(len(o.get("localStorage") or []) for o in d.get("origins") or [])
        log(f"已采集登录态 cookies={len(d.get('cookies') or [])} localStorage={ls_n}")
        if ls_n == 0:
            log("⚠ localStorage 为空——这份 jar 不能用于零扫码续期")
    except Exception:
        log("浏览器段异常，回落老流程:\n" + traceback.format_exc()[:1200])
        return None
    finally:
        try:
            if ctx is not None:
                ctx.close()
        except Exception:
            pass
        try:
            if pw is not None:
                pw.stop()
        except Exception:
            pass

    # poll 拿凭证（上面若已兜底拿到就不再问一次；至此浏览器已关，login 的 state 仍在）
    if tok is None:
        log("正在获取 Token…")
        tok = poll_token("cn")
    if not tok or not tok.get("uid"):
        log("获取 Token 失败（可能授权未完成）")
        return None

    uid = tok["uid"]

    # jar / profile 按 uid 落位，供 wb-reauth.py 复用
    final_jar = os.path.join(JAR_DIR, f"{uid[:8]}-add-{ts}.jar")
    try:
        shutil.move(jar_tmp, final_jar)
        os.chmod(final_jar, 0o600)
        log(f"jar 已落位 accounts/{os.path.basename(final_jar)}")
    except Exception as e:
        log(f"jar 落位失败: {e}")

    final_prof = os.path.join(SESS_ROOT, uid[:8])
    if os.path.isdir(final_prof):
        shutil.rmtree(final_prof, ignore_errors=True)
    try:
        shutil.move(tmp_prof, final_prof)
    except Exception as e:
        log(f"profile 落位失败（不影响凭证）: {e}")

    tok["_jar"] = final_jar
    tok["_profile"] = final_prof
    return tok

# ---------------------------------------------------------------- 落盘 + 签到

def save_auth(tok, realm):
    uid = tok["uid"]
    auth_file = os.path.join(AUTH_DIR, f"workbuddy-{uid}.json")
    expires_in = int(tok.get("expires_in") or 7200)
    obj = {
        "account": {
            "uid": uid,
            "enterpriseId": tok.get("enterprise_id") or "",
            "nickname": tok.get("nickname") or "",
        },
        "auth": {
            "accessToken": tok.get("access_token") or "",
            "refreshToken": tok.get("refresh_token") or "",
            "expiresAt": int(time.time()) + expires_in,
            "domain": tok.get("domain") or "",
            "realm": realm,
        },
    }
    if os.path.exists(auth_file):
        bak = f"{auth_file}.bak-{time.strftime('%Y%m%d-%H%M%S')}"
        shutil.copy2(auth_file, bak)
        print(f"  旧凭证已备份 → {os.path.basename(bak)}")
    tmp = auth_file + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(obj, f, indent=2, ensure_ascii=False)
    os.replace(tmp, auth_file)
    try:
        os.chmod(auth_file, 0o600)
    except OSError:
        pass
    return auth_file


def do_checkin(tok):
    """国内版每日签到（失败不影响登录）。"""
    print("正在执行每日签到...")
    h = {
        "Authorization": "Bearer " + (tok.get("access_token") or ""),
        "Accept": "application/json",
        "Content-Type": "application/json",
        "X-User-Id": tok.get("uid") or "",
    }
    eid = tok.get("enterprise_id") or ""
    if eid:
        h["X-Enterprise-Id"] = eid
        h["X-Tenant-Id"] = eid
    if tok.get("domain"):
        h["X-Domain"] = tok["domain"]
    req = urllib.request.Request(
        "https://www.codebuddy.cn/v2/billing/meter/daily-checkin",
        method="POST", data=b"{}", headers=h)
    try:
        with urllib.request.urlopen(req, timeout=15) as r:
            body = json.loads(r.read().decode() or "{}")
        print(f"签到成功: {body.get('data')}" if body.get("code") == 0
              else f"签到返回: {body.get('msg')}")
    except Exception as e:
        print(f"签到未完成 (不影响登录): {e}")


# ---------------------------------------------------------------- main

def choose_realm(argv):
    for a in argv:
        if a in ("cn", "global"):
            return a
    print("============================================================")
    print("  WorkBuddy 登录与凭证保存")
    print("============================================================")
    print("请选择登录版本：")
    print("  1) 国内版 (codebuddy.cn) [默认]")
    print("  2) 国际版 (workbuddy.ai)")
    choice = input("请输入序号 (1 或 2，直接回车默认 1): ").strip()
    return "global" if choice == "2" else "cn"


def smoke_browser():
    """只验证「浏览器能起、授权页能开」，不扫码、不写 auths、不采 jar。"""
    from playwright.sync_api import sync_playwright

    res = run_login("--realm=cn", "url")
    url = (res.stdout or "").strip().splitlines()[-1]
    print("授权地址:", url)
    tmp = os.path.join(SESS_ROOT, f"_smoke-{time.strftime('%Y%m%d-%H%M%S')}")
    os.makedirs(tmp, exist_ok=True)
    pw = sync_playwright().start()
    ctx = pw.chromium.launch_persistent_context(
        user_data_dir=tmp, headless=True, no_viewport=True,
        args=["--window-size=1200,900"])
    try:
        p = ctx.pages[0] if ctx.pages else ctx.new_page()
        p.goto(url, wait_until="domcontentloaded", timeout=30000)
        p.wait_for_timeout(4000)
        txt = p.evaluate("(document.body.innerText||'').replace(/\\s+/g,' ')")
        print("页面文字:", txt[:160])
        print("扫码入口在:", ("扫码" in txt) or ("微信" in txt))
        print("URL:", p.url)
        return 0
    finally:
        try:
            ctx.close()
            pw.stop()
        except Exception:
            pass
        shutil.rmtree(tmp, ignore_errors=True)


def main():
    argv = sys.argv[1:]
    legacy = "--legacy" in argv
    realm = choose_realm(argv)

    if "--check" in argv:
        # 自检：只验证环境，不发起任何登录
        ok = ensure_playwright(realm)
        print(f"解释器: {sys.executable}")
        print(f"playwright: {'ok' if ok else '不可用'}")
        print(f"venv python: {VENV_PY} {'存在' if os.path.exists(VENV_PY) else '缺失'}")
        print(f"login 二进制: {LOGIN_BIN} {'存在' if os.path.exists(LOGIN_BIN) else '缺失'}")
        return 0 if ok else 2

    if "--smoke" in argv:
        # 冒烟：起浏览器开一次授权页就关，不扫码、不落盘
        if not ensure_playwright(realm):
            print("playwright 不可用")
            return 2
        return smoke_browser()


    # 登录方式由控制台的 LoginModal 选择，经环境变量传进来：
    #   new    = 采集登录态（起 Playwright 窗口扫码，采 jar，可零扫码续期）
    #   legacy = 只取凭证（只出授权链接，用系统浏览器扫，不采 jar）
    method = os.environ.get("WB_LOGIN_METHOD", "").strip().lower()
    if method not in ("new", "legacy"):
        method = "legacy" if legacy else "new"
    log(f"登录方式: {method}（realm={realm}）")

    tok = None
    if realm == "cn" and method == "new":
        if ensure_playwright(realm):
            tok = flow_cn_playwright()
            if tok is None:
                # 选了「新方法」就不自动回落：回落会静默变成「号加上了但没有 jar」，
                # 这种半成功最难查。失败直接报错，让人在弹窗里改用「老方法」重试。
                log("新方法未完成。请在弹窗里取消，改用「老方法 · 只取凭证」重试。")
                return 3
        else:
            log("playwright 不可用。请改用「老方法 · 只取凭证」重试。")
            return 3

    if tok is None:
        tok = flow_legacy(realm)
    if not tok:
        print("登录失败")
        return 1

    auth_file = save_auth(tok, realm)
    if realm == "cn":
        do_checkin(tok)

    print("\n============================================================")
    print("  登录成功")
    print(f"  UID: {tok.get('uid')}")
    print(f"  昵称: {tok.get('nickname') or '（未获取）'}")
    print(f"  版本: {realm}")
    print(f"  凭证: {auth_file}")
    if tok.get("_jar"):
        print(f"  登录态 jar: {tok['_jar']}")
        print(f"  profile: {tok['_profile']}")
        print("  → 以后可用 scripts/wb-reauth.py --uid %s 零扫码续期" % tok["uid"][:8])
    else:
        print("  ⚠ 本次没采到 jar，这个号只能用人工扫码续期")
    print("============================================================")
    return 0


if __name__ == "__main__":
    sys.exit(main())
