@echo off
chcp 65001 >nul
REM 构建宿主(go-daemon.exe / headless) 与全部插件。用法：
REM   build.bat                使用默认版本 dev
REM   build.bat -Version 0.1.0 指定版本
REM   build.bat -Headless      仅构建 headless 宿主
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0build.ps1" %*
