@echo off
chcp 65001 >nul
cd /d "%~dp0"

set OUTDIR=dist
set CGO_ENABLED=0
set GOOS=windows
set GOARCH=amd64

echo ============================================
echo  乐享同步 构建脚本
echo  输出目录: %OUTDIR%\
echo ============================================
echo.

where go >nul 2>nul
if errorlevel 1 (
    echo [错误] 未找到 go 命令，需要 Go 1.21+ 并加入 PATH
    exit /b 1
)
echo [信息] 编译环境:
go version
echo.

if exist "%OUTDIR%" rmdir /s /q "%OUTDIR%"
mkdir "%OUTDIR%"

echo [1/2] 构建同步主程序 lexiang-sync.exe ...
go build -trimpath -ldflags "-H windowsgui -s -w" -o "%OUTDIR%\lexiang-sync.exe" .
if errorlevel 1 goto fail

echo [2/2] 构建配置生成器 lexiang-config-gen.exe ...
go build -trimpath -ldflags "-s -w" -o "%OUTDIR%\lexiang-config-gen.exe" .\configgen
if errorlevel 1 goto fail

echo.
echo ============================================
echo  构建完成，产物在 %OUTDIR%\ 目录:
echo ============================================
dir /b "%OUTDIR%"
echo.
echo 使用方式:
echo   %OUTDIR%\lexiang-config-gen.exe   浏览器里生成 config.json
echo   %OUTDIR%\lexiang-sync.exe         启动目录同步
exit /b 0

:fail
echo.
echo [失败] 编译未通过，请查看上面的 Go 报错信息
exit /b 1
