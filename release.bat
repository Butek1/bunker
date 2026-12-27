@echo off
chcp 65001 >nul
setlocal EnableDelayedExpansion

set "BASE=%~dp0"
cd /d "%BASE%"

set "PATH=C:\Program Files\Git\cmd;C:\Program Files\GitHub CLI;%PATH%"
set "REPO=Butek1/bunker"
set "PACK_DIR=Bunker_Server"
set "NOTES_FILE=%TEMP%\bunker_release_notes_%RANDOM%_%RANDOM%.txt"
set "PACK_CREATED="

echo ==================================================
echo      Bunker — Упаковка и публикация на GitHub
echo ==================================================
echo.
echo Что опубликовать в релизе?
echo   [1] Только клиент ^(Bunker.exe^)
echo   [2] Только сервер ^(bunker-server.exe + Bunker_Server.zip^)
echo   [3] Оба ^(Клиент + Сервер^) [по умолчанию]
echo.
set /p "TARGET=Выберите вариант [1 / 2 / Enter = 3]: "
if "%TARGET%"=="" set "TARGET=3"

if not "%TARGET%"=="1" if not "%TARGET%"=="2" if not "%TARGET%"=="3" goto :bad_target

where git >nul 2>&1
if errorlevel 1 (
    echo ОШИБКА: git не найден в PATH.
    goto :fail
)
where gh >nul 2>&1
if errorlevel 1 (
    echo ОШИБКА: GitHub CLI ^(gh^) не найден в PATH.
    goto :fail
)
if not "%TARGET%"=="1" (
    where tar >nul 2>&1
    if errorlevel 1 (
        echo ОШИБКА: tar не найден ^(нужен для сборки Bunker_Server.zip^).
        goto :fail
    )
)

:: Читаем версии строго из констант AppVersion/ServerVersion
set "APP_VER="
set "SRV_VER="

if "%TARGET%"=="1" goto :read_app_ver
if "%TARGET%"=="2" goto :read_srv_ver
goto :read_both

:read_app_ver
for /f "tokens=2 delims==" %%A in ('findstr /c:"AppVersion = " updater.go 2^>nul') do (
    set "RAW=%%A"
    set "RAW=!RAW: =!"
    set "RAW=!RAW:"=!"
    if not "!RAW!"=="" set "APP_VER=!RAW!"
)
if "!APP_VER!"=="" (
    echo ОШИБКА: не удалось определить AppVersion из updater.go.
    goto :fail
)
set "CUR_VER=!APP_VER!"
goto :version_ready

:read_srv_ver
for /f "tokens=2 delims==" %%A in ('findstr /c:"ServerVersion = " cmd\fileserver\main.go 2^>nul') do (
    set "RAW=%%A"
    set "RAW=!RAW: =!"
    set "RAW=!RAW:"=!"
    if not "!RAW!"=="" set "SRV_VER=!RAW!"
)
if "!SRV_VER!"=="" (
    echo ОШИБКА: не удалось определить ServerVersion из cmd\fileserver\main.go.
    goto :fail
)
set "CUR_VER=!SRV_VER!"
goto :version_ready

:read_both
for /f "tokens=2 delims==" %%A in ('findstr /c:"AppVersion = " updater.go 2^>nul') do (
    set "RAW=%%A"
    set "RAW=!RAW: =!"
    set "RAW=!RAW:"=!"
    if not "!RAW!"=="" set "APP_VER=!RAW!"
)
for /f "tokens=2 delims==" %%A in ('findstr /c:"ServerVersion = " cmd\fileserver\main.go 2^>nul') do (
    set "RAW=%%A"
    set "RAW=!RAW: =!"
    set "RAW=!RAW:"=!"
    if not "!RAW!"=="" set "SRV_VER=!RAW!"
)
if "!APP_VER!"=="" (
    echo ОШИБКА: не удалось определить AppVersion из updater.go.
    goto :fail
)
if "!SRV_VER!"=="" (
    echo ОШИБКА: не удалось определить ServerVersion из cmd\fileserver\main.go.
    goto :fail
)
if not "!APP_VER!"=="!SRV_VER!" (
    echo ОШИБКА: AppVersion ^(!APP_VER!^) и ServerVersion ^(!SRV_VER!^) не совпадают.
    echo Синхронизируйте версии в updater.go и cmd\fileserver\main.go перед релизом.
    goto :fail
)
set "CUR_VER=!APP_VER!"

:version_ready
echo.
echo Текущая версия в коде: v!CUR_VER!
set /p "VER=Версия релиза [Enter = !CUR_VER!]: "
if "!VER!"=="" set "VER=!CUR_VER!"
if "!VER:~0,1!"=="v" set "VER=!VER:~1!"
if "!VER:~0,1!"=="V" set "VER=!VER:~1!"

echo(!VER!| findstr /r "^[0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*$" >nul
if errorlevel 1 (
    echo ОШИБКА: версия "!VER!" имеет неверный формат. Ожидается X.Y.Z, например 1.0.2.
    goto :fail
)

:: Проверяем ветку и чистоту рабочего дерева
set "BRANCH="
for /f "delims=" %%B in ('git rev-parse --abbrev-ref HEAD 2^>nul') do set "BRANCH=%%B"
if not "!BRANCH!"=="main" (
    echo ОШИБКА: релиз нужно запускать из ветки main ^(сейчас: !BRANCH!^).
    goto :fail
)
set "DIRTY="
for /f "delims=" %%B in ('git status --porcelain') do set "DIRTY=1"
if defined DIRTY (
    echo ОШИБКА: в рабочем дереве есть незакоммиченные изменения.
    echo Закоммитьте их перед запуском release.bat:
    git status --short
    goto :fail
)

:: Заметки читаем с отключённым delayed expansion и сохраняем в файл,
:: чтобы символы !, %, кавычки и & не ломали аргументы gh.
call :read_notes
if defined NOTES_ERR (
    echo ОШИБКА: не удалось сохранить заметки релиза во временный файл.
    goto :fail
)

set "ASSETS="
set "REL_TITLE=Bunker v!VER!"

if "%TARGET%"=="1" (
    set ASSETS="Bunker.exe"
    set "REL_TITLE=Bunker Client v!VER!"
    if not exist "Bunker.exe" (
        echo ОШИБКА: Bunker.exe не найден. Соберите клиент перед релизом.
        goto :fail
    )
)

if "%TARGET%"=="2" (
    set ASSETS="bunker-server.exe" "Bunker_Server.zip"
    set "REL_TITLE=Bunker Server v!VER!"
)

if "%TARGET%"=="3" (
    set ASSETS="Bunker.exe" "bunker-server.exe" "Bunker_Server.zip"
    set "REL_TITLE=Bunker v!VER!"
)

if not "%TARGET%"=="1" (
    if not exist "bunker-server.exe" (
        echo ОШИБКА: bunker-server.exe не найден. Соберите сервер перед релизом.
        goto :fail
    )
    if not exist "Mumble\server\mumble-server.exe" (
        echo ОШИБКА: Mumble\server\mumble-server.exe не найден.
        goto :fail
    )
    if not exist "Mumble\server\mumble-server.ini" (
        echo ОШИБКА: Mumble\server\mumble-server.ini не найден.
        goto :fail
    )
    if not exist "mediamtx_v1.22.0\mediamtx.exe" (
        echo ОШИБКА: mediamtx_v1.22.0\mediamtx.exe не найден.
        goto :fail
    )
    if not exist "mediamtx_v1.22.0\mediamtx.yml" (
        echo ОШИБКА: mediamtx_v1.22.0\mediamtx.yml не найден.
        goto :fail
    )
)

if "%TARGET%"=="3" if not exist "Bunker.exe" (
    echo ОШИБКА: Bunker.exe не найден. Соберите клиент перед релизом.
    goto :fail
)

echo.
if "%TARGET%"=="1" (
    echo [1/3] Пропускаем упаковку сервера ^(выбран только клиент^)...
    goto :pack_done
)

echo [1/3] Упаковка чистого серверного архива Bunker_Server.zip...
if exist "%PACK_DIR%" (
    rmdir /s /q "%PACK_DIR%"
    if exist "%PACK_DIR%" (
        echo ОШИБКА: не удалось удалить старую папку %PACK_DIR%.
        goto :fail
    )
)
if exist "Bunker_Server.zip" (
    del /f /q "Bunker_Server.zip"
    if exist "Bunker_Server.zip" (
        echo ОШИБКА: не удалось удалить старый Bunker_Server.zip ^(файл занят?^).
        goto :fail
    )
)

set "PACK_CREATED=1"
mkdir "%PACK_DIR%\Mumble\server"
if errorlevel 1 goto :pack_fail
mkdir "%PACK_DIR%\mediamtx_v1.22.0"
if errorlevel 1 goto :pack_fail

copy /y "bunker-server.exe" "%PACK_DIR%\" >nul
if errorlevel 1 goto :pack_fail
copy /y "Mumble\server\mumble-server.exe" "%PACK_DIR%\Mumble\server\" >nul
if errorlevel 1 goto :pack_fail
copy /y "Mumble\server\mumble-server.ini" "%PACK_DIR%\Mumble\server\" >nul
if errorlevel 1 goto :pack_fail
copy /y "mediamtx_v1.22.0\mediamtx.exe" "%PACK_DIR%\mediamtx_v1.22.0\" >nul
if errorlevel 1 goto :pack_fail
copy /y "mediamtx_v1.22.0\mediamtx.yml" "%PACK_DIR%\mediamtx_v1.22.0\" >nul
if errorlevel 1 goto :pack_fail

if exist "Mumble\server\*.dll" copy /y "Mumble\server\*.dll" "%PACK_DIR%\Mumble\server\" >nul 2>&1

(
echo === Bunker Server — Быстрый запуск ===
echo.
echo 1. Распакуйте папку Bunker_Server целиком в любое место ^(например, C:\Bunker_Server^).
echo 2. Запустите bunker-server.exe.
echo 3. В консоли введите команду:
echo    setup
echo    и задайте внешний IP, порты Mumble / MediaMTX / FileServer, пароль Mumble и лимит диска.
echo 4. Сервер сам поднимет Mumble и MediaMTX и выдаст инвайт-ссылку вида:
echo    md://IP:64738:8554:8443/INV-XXXX
echo 5. Для автообновления сервера с GitHub введите в консоли команду:
echo    update
) > "%PACK_DIR%\Как_запустить_сервер.txt"
if not exist "%PACK_DIR%\Как_запустить_сервер.txt" goto :pack_fail

tar -a -cf "Bunker_Server.zip" "%PACK_DIR%"
if errorlevel 1 goto :pack_fail
if not exist "Bunker_Server.zip" goto :pack_fail

:pack_done
echo [2/3] Отправка коммита в GitHub ^(git push^)...
git push origin main
if errorlevel 1 (
    echo ОШИБКА: не удалось отправить коммит в GitHub!
    goto :fail
)

echo [3/3] Публикация релиза v!VER! на GitHub Releases...
set "TAG=v!VER!"
gh release view "%TAG%" --repo "%REPO%" >nul 2>&1
if errorlevel 1 goto :create_release

echo Релиз %TAG% уже существует — обновляем описание и ассеты...
gh release edit "%TAG%" --repo "%REPO%" --title "%REL_TITLE%" --notes-file "%NOTES_FILE%"
if errorlevel 1 goto :release_fail
gh release upload "%TAG%" %ASSETS% --repo "%REPO%" --clobber
if errorlevel 1 goto :release_fail
goto :release_done

:create_release
gh release create "%TAG%" %ASSETS% --repo "%REPO%" --title "%REL_TITLE%" --notes-file "%NOTES_FILE%"
if errorlevel 1 goto :release_fail

:release_done
if defined PACK_CREATED if exist "%PACK_DIR%" rmdir /s /q "%PACK_DIR%"
if exist "%NOTES_FILE%" del /f /q "%NOTES_FILE%" >nul 2>&1

echo.
echo ==================================================
echo   Готово. Релиз v!VER! опубликован на GitHub.
echo ==================================================
pause
exit /b 0

:read_notes
setlocal DisableDelayedExpansion
set "NOTES="
set /p "NOTES=Что добавлено в этой версии: "
if not defined NOTES set "NOTES=Обновление Bunker v%VER%"
powershell -NoProfile -ExecutionPolicy Bypass -Command "$n = $env:NOTES; if ($null -eq $n) { $n = '' }; [IO.File]::WriteAllText($env:NOTES_FILE, $n, (New-Object System.Text.UTF8Encoding($false)))"
if errorlevel 1 (
    endlocal & set "NOTES_ERR=1"
) else (
    endlocal & set "NOTES_ERR="
)
exit /b 0

:bad_target
echo Неверный выбор. Укажите 1, 2 или 3.
pause
exit /b 1

:pack_fail
echo ОШИБКА: не удалось упаковать Bunker_Server.zip.
goto :fail

:release_fail
echo ОШИБКА: не удалось опубликовать релиз на GitHub!
goto :fail

:fail
if defined PACK_CREATED if exist "%PACK_DIR%" rmdir /s /q "%PACK_DIR%"
if exist "%NOTES_FILE%" del /f /q "%NOTES_FILE%" >nul 2>&1
pause
exit /b 1
