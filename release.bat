@echo off
chcp 65001 >nul
setlocal EnableDelayedExpansion

set "BASE=%~dp0"
cd /d "%BASE%"

set "PATH=C:\Program Files\Go\bin;C:\msys64\ucrt64\bin;C:\Program Files\GitHub CLI;%PATH%"

echo ==================================================
echo        Bunker — Сборка и публикация релиза
echo ==================================================
echo.

:: Определяем текущую версию из кода (AppVersion)
set "CUR_VER=1.0.1"
for /f "tokens=2 delims==" %%A in ('findstr /r "AppVersion.*=" updater.go main.go 2^>nul') do (
    set "RAW=%%~A"
    set "RAW=!RAW: =!"
    set "RAW=!RAW:"=!"
    if not "!RAW!"=="" set "CUR_VER=!RAW!"
)

set /p "VER=Версия релиза [Enter = %CUR_VER%]: "
if "%VER%"=="" set "VER=%CUR_VER%"
if "%VER:~0,1%"=="v" set "VER=%VER:~1%"

set /p "NOTES=Что добавлено в этой версии: "
if "%NOTES%"=="" set "NOTES=Обновление Bunker v%VER%"

echo.
echo [1/5] Сборка Bunker.exe и bunker-server.exe (v%VER%)...
go build -ldflags="-s -w -H=windowsgui" -o Bunker.exe .
if errorlevel 1 (
    echo ОШИБКА сборки Bunker.exe!
    pause
    exit /b 1
)

go build -ldflags="-s -w" -o bunker-server.exe ./cmd/fileserver
if errorlevel 1 (
    echo ОШИБКА сборки bunker-server.exe!
    pause
    exit /b 1
)

if exist "test_user2" copy /y "Bunker.exe" "test_user2\Bunker.exe" >nul

echo [2/5] Упаковка чистого серверного архива Bunker_Server.zip...
if exist "Bunker_Server" rmdir /s /q "Bunker_Server"
if exist "Bunker_Server.zip" del /f /q "Bunker_Server.zip"

mkdir "Bunker_Server\Mumble\server"
mkdir "Bunker_Server\mediamtx_v1.22.0"

copy /y "bunker-server.exe" "Bunker_Server\" >nul
copy /y "Mumble\server\*.exe" "Bunker_Server\Mumble\server\" >nul 2>&1
copy /y "Mumble\server\*.dll" "Bunker_Server\Mumble\server\" >nul 2>&1
copy /y "Mumble\server\mumble-server.ini" "Bunker_Server\Mumble\server\" >nul 2>&1
copy /y "mediamtx_v1.22.0\mediamtx.exe" "Bunker_Server\mediamtx_v1.22.0\" >nul 2>&1
copy /y "mediamtx_v1.22.0\mediamtx.yml" "Bunker_Server\mediamtx_v1.22.0\" >nul 2>&1

(
echo === Bunker Server — Быстрый запуск ===
echo.
echo 1. Распакуйте папку Bunker_Server целиком в любое место ^(например, C:\Bunker_Server^\^).
echo 2. Запустите bunker-server.exe.
echo 3. В консоли введите команду:
echo    setup
echo    и задайте внешний IP, порты Mumble / MediaMTX / FileServer, пароль Mumble и лимит диска.
echo 4. Сервер сам поднимет Mumble и MediaMTX и выдаст инвайт-ссылку вида:
echo    md://IP:64738:8554:8443/INV-XXXX
echo 5. Для автообновления сервера с GitHub введите в консоли команду:
echo    update
) > "Bunker_Server\Как_запустить_сервер.txt"

tar -a -cf "Bunker_Server.zip" "Bunker_Server"

echo [3/5] Отправка изменений кода в GitHub (git push)...
git add -A
git diff --cached --quiet || git commit -m "Release v%VER%: %NOTES%"
git push origin main

echo [4/5] Публикация релиза v%VER% на GitHub Releases...
gh release delete "v%VER%" -y --cleanup-tag >nul 2>&1
gh release delete "%VER%" -y --cleanup-tag >nul 2>&1
gh release create "v%VER%" "Bunker.exe" "bunker-server.exe" "Bunker_Server.zip" --title "Bunker v%VER%" --notes "%NOTES%"

echo [5/5] Очистка временной папки Bunker_Server...
if exist "Bunker_Server" rmdir /s /q "Bunker_Server"

echo.
echo ==================================================
echo   Готово! Релиз v%VER% опубликован на GitHub!
echo ==================================================
pause

