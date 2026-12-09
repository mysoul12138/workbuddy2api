@echo off
chcp 65001 >nul
rem Stop the workbuddy2api service. Pure ASCII on purpose (see credit.cmd note).
echo Stopping workbuddy2api service...
taskkill /f /im workbuddy2api.exe >nul 2>&1
echo Done.
timeout /t 2 >nul
