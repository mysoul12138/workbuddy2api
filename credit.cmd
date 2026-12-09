@echo off
chcp 65001 >nul
rem ============================================================
rem credit.cmd - WorkBuddy credit report (one click, same as ./credit.sh)
rem
rem Usage:
rem   double-click        -> pretty report (credit.exe -pretty)
rem   credit.cmd -json    -> raw JSON
rem
rem KEEP THIS FILE PURE ASCII. A single .cmd that mixes "chcp 65001" with
rem non-ASCII text makes cmd.exe lose its read position in the batch file and
rem hang silently: the window stays open forever with no output. Chinese text
rem in the report comes from credit.exe, not from this file.
rem ============================================================

rem Switch to the script folder so auths/ and credit.exe are found (a
rem double-clicked .cmd starts with its cwd set to System32).
cd /d "%~dp0"

rem Locate the Go toolchain: PATH first, then the two known install paths.
rem Resolved OUTSIDE any parenthesized block - inside a block the variable
rem would be expanded with the value from parse time.
set GOEXE=
for %%G in (go.exe) do set GOEXE=%%~$PATH:G
if not defined GOEXE if exist "H:\tools\go\bin\go.exe" set GOEXE=H:\tools\go\bin\go.exe
if not defined GOEXE if exist "E:\Tools\go\bin\go.exe" set GOEXE=E:\Tools\go\bin\go.exe

rem Rebuild the binary when it is missing (README: go build -o credit ./cmd/credit)
if not exist credit.exe (
    echo credit.exe not found - building, please wait...
    if not defined GOEXE (
        echo Build failed: Go not found. Install Go or add it to PATH.
        pause
        exit /b 1
    )
    "%GOEXE%" build -o credit.exe ./cmd/credit
    if errorlevel 1 (
        echo Build failed: please check the Go environment.
        pause
        exit /b 1
    )
)

rem -json passes raw output through; anything else uses the pretty report.
if /i "%~1"=="-json" (
    credit.exe
) else (
    credit.exe -pretty
)

rem Keep the window open on double-click; set SKIP_PAUSE=1 to skip it.
echo.
if not "%SKIP_PAUSE%"=="1" pause
