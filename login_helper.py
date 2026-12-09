import json
import os
import sys
import time
import urllib.request
import urllib.error
import subprocess

# 路径按脚本自身所在目录推导（Mac / Windows 通用），不再写死盘符。
BASE_DIR = os.path.dirname(os.path.abspath(__file__))
CONFIG_PATH = os.path.join(BASE_DIR, "config.json")
AUTH_DIR = BASE_DIR + "/auths"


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

print("============================================================")
print("  WorkBuddy OAuth 登录与凭证保存")
print("============================================================")
print("请选择登录版本：")
print("  1) 国内版 (codebuddy.cn) [默认]")
print("  2) 国际版 (workbuddy.ai)")
choice = input("请输入序号 (1 或 2，直接回车默认 1): ").strip()
realm = "global" if choice == "2" else "cn"

print(f"\n正在生成 [{realm}] 登录授权地址...")
try:
    # 强制 utf-8 解码：login.exe(Go) 输出 UTF-8，Windows 默认 GBK 会在中文昵称处崩
    res = subprocess.run([LOGIN_BIN, f"--realm={realm}", "url"], capture_output=True, text=True, encoding="utf-8", errors="replace", check=True)
    auth_url = res.stdout.strip()
except Exception as e:
    print(f"获取授权地址失败: {e}")
    print(f"  尝试的 login 二进制: {LOGIN_BIN}")
    sys.exit(1)

print("\n请在浏览器中打开以下链接完成扫码登录：\n")
print(f"  {auth_url}\n")

# 尝试自动在浏览器中打开
try:
    import webbrowser
    webbrowser.open(auth_url)
    print("(已尝试在默认浏览器中自动打开该链接)")
except Exception:
    pass

input("\n扫码授权完成后，按回车键继续获取凭证: ")

print("\n正在获取 Token...")
try:
    res = subprocess.run([LOGIN_BIN, f"--realm={realm}", "poll"], capture_output=True, text=True, encoding="utf-8", errors="replace", check=True)
    login_data = json.loads(res.stdout.strip())
except Exception as e:
    print(f"获取 Token 失败。请确认是否已在网页端完成授权: {e}")
    sys.exit(1)

token = login_data.get("access_token", "")
refresh = login_data.get("refresh_token", "")
expires_in = login_data.get("expires_in", 7200)
domain = login_data.get("domain", "")
user_id = login_data.get("uid", "")
enterprise_id = login_data.get("enterprise_id", "")
nickname = login_data.get("nickname", "")

if not user_id:
    print("无法获取 uid，凭证无效")
    sys.exit(1)

expires_at = int(time.time()) + int(expires_in)

# 国内版每日签到
if realm == "cn":
    print("正在执行每日签到...")
    try:
        headers = {
            "Authorization": "Bearer " + token,
            "Accept": "application/json",
            "Content-Type": "application/json",
            "X-User-Id": user_id,
        }
        if enterprise_id:
            headers["X-Enterprise-Id"] = enterprise_id
            headers["X-Tenant-Id"] = enterprise_id
        if domain:
            headers["X-Domain"] = domain

        req = urllib.request.Request(
            "https://www.codebuddy.cn/v2/billing/meter/daily-checkin",
            method="POST",
            data=b"{}",
            headers=headers
        )
        with urllib.request.urlopen(req, timeout=15) as r:
            body = json.loads(r.read().decode() or "{}")
            if body.get("code") == 0:
                print(f"签到成功: {body.get('data')}")
            else:
                print(f"签到返回: {body.get('msg')}")
    except Exception as e:
        print(f"签到未完成 (不影响登录): {e}")

# 保存 auth 文件
auth_file = os.path.join(AUTH_DIR, f"workbuddy-{user_id}.json")
auth_obj = {
    "account": {
        "uid": user_id,
        "enterpriseId": enterprise_id,
        "nickname": nickname
    },
    "auth": {
        "accessToken": token,
        "refreshToken": refresh,
        "expiresAt": expires_at,
        "domain": domain,
        "realm": realm
    }
}

with open(auth_file, "w", encoding="utf-8") as f:
    json.dump(auth_obj, f, indent=2, ensure_ascii=False)
try:
    os.chmod(auth_file, 0o600)  # 与网关自身落盘的权限保持一致
except OSError:
    pass

print("\n============================================================")
print(f"  登录成功并已落盘！")
print(f"  UID: {user_id}")
print(f"  Nickname: {nickname or '（未获取）'}")
print(f"  版本: {realm}")
print(f"  凭证路径: {auth_file}")
print("============================================================")
