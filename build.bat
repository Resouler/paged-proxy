@echo off
cd /d "H:\TurtleTest\Workspaces\paged-proxy"
taskkill /F /IM paged_proxy.exe >nul 2>&1
"C:\Program Files\Go\bin\go.exe" build -o paged_proxy.exe . || exit /b 1
paged_proxy.exe -self-test || exit /b 1

set "DEST=%USERPROFILE%\.lmstudio\extensions\backends\llama.cpp-win-x86_64-nvidia-cuda12-avx2-prism-2.86.1\prism"
copy /Y "paged_proxy.exe" "%DEST%\paged_proxy.exe" >nul

start "" /D "%DEST%" "%DEST%\paged_proxy.exe"
