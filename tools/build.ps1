<#
.SYNOPSIS 构建 UFS Node 宿主（Windows 有托盘 + 无控制台）与全部插件
.PARAMETER Version 注入 main.version（默认 dev）
.PARAMETER Headless 仅构建无托盘变体（Windows 服务 / 纯服务器场景，需显式指定）
#>
[CmdletBinding()]
param(
    [string]$Version = "dev",
    [switch]$Headless
)

# 统一编码：解决中文在 Windows PowerShell(GBK/936) 下显示乱码
if ($Host.Name -match 'ConsoleHost') { chcp 65001 > $null }
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$OutputEncoding = [System.Text.Encoding]::UTF8

# 项目根目录（tools/ 的父目录）：无论从哪个目录调用都能正确构建
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

$ErrorActionPreference = 'Stop'

$ldflags = "-s -w -X main.version=$Version"
$pluginDir = "plugins"

if (!(Test-Path $pluginDir)) {
    New-Item -ItemType Directory -Path $pluginDir | Out-Null
}

function Build-Host {
    param([string]$Tag, [string]$Out)
    Write-Host "==> 构建宿主 ($Tag) -> $Out"
    if ($Tag) {
        & go build -trimpath -ldflags "-H=windowsgui $ldflags" -tags $Tag -o $Out .
    } else {
        & go build -trimpath -ldflags "-H=windowsgui $ldflags" -o $Out .
    }
}

if ($Headless) {
    # 仅构建无托盘变体（Windows 服务 / 纯服务器场景，需显式指定）
    Build-Host -Tag "headless" -Out "go-daemon-windows-headless.exe"
} else {
    # Windows 默认：有托盘 + 无控制台（GUI 子系统，符合"只要无 console"）
    Build-Host -Tag "" -Out "go-daemon.exe"
}

# 构建 plugins/ 下每个插件目录 -> plugins/<name>.exe
if (Test-Path plugin) {
    Get-ChildItem -Directory plugin | ForEach-Object {
        $name = $_.Name
        $out = Join-Path $pluginDir ($name + ".exe")
        Write-Host "==> 构建插件 $name -> $out"
        go build -trimpath -ldflags $ldflags -o $out ./plugin/$name
    }
} else {
    Write-Host "（无 plugin/ 目录，跳过插件构建）"
}

Write-Host "构建完成"
