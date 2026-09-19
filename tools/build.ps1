<#
.SYNOPSIS 构建 UFS Node 宿主（GUI + headless）与全部插件
.PARAMETER Version 注入 main.version（默认 dev）
.PARAMETER Headless 仅构建 headless 宿主
#>
[CmdletBinding()]
param(
    [string]$Version = "dev",
    [switch]$Headless
)

$ErrorActionPreference = 'Stop'

$ldflags = "-X main.version=$Version"
$pluginDir = "plugins"

if (!(Test-Path $pluginDir)) {
    New-Item -ItemType Directory -Path $pluginDir | Out-Null
}

function Build-Host {
    param([string]$Tag, [string]$Out)
    Write-Host "==> 构建宿主 ($Tag) -> $Out"
    if ($Tag) {
        & go build -ldflags "-H=windowsgui $ldflags" -tags $Tag -o $Out .
    } else {
        & go build -ldflags "-H=windowsgui $ldflags" -o $Out .
    }
}

if ($Headless) {
    Build-Host -Tag "headless" -Out "go-daemon-windows-headless.exe"
} else {
    Build-Host -Tag "" -Out "go-daemon.exe"
    Build-Host -Tag "headless" -Out "go-daemon-windows-headless.exe"
}

# 构建 plugins/ 下每个插件目录 -> plugins/<name>.exe
if (Test-Path plugin) {
    Get-ChildItem -Directory plugin | ForEach-Object {
        $name = $_.Name
        $out = Join-Path $pluginDir ($name + ".exe")
        Write-Host "==> 构建插件 $name -> $out"
        go build -ldflags $ldflags -o $out ./plugin/$name
    }
} else {
    Write-Host "（无 plugin/ 目录，跳过插件构建）"
}

Write-Host "构建完成"
