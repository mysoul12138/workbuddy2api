@echo off
chcp 65001 >nul
rem Start the workbuddy2api service (listens on port 7863) in a visible window.
rem Pure ASCII on purpose - see the header note in credit.cmd.
cd /d "%~dp0"
echo Starting workbuddy2api service (port 7863)...
workbuddy2api.exe -config config.json
pause
