@echo off
chcp 65001 >nul
rem Add a WorkBuddy account by running the interactive device-code login helper.
rem Credentials are written into auths/. Pure ASCII on purpose (see credit.cmd).
cd /d "%~dp0"
python login_helper.py
echo.
pause
