@echo off
rem nock, vendored: the code is in .nock\core and belongs to this project.
rem It needs Python 3.12 or newer and nothing else; NOCK_PYTHON picks the interpreter.
rem NOCK_SOURCE runs nock from elsewhere, such as a checkout's src\.
setlocal
set "shim_path=%~dp0core"
if defined NOCK_SOURCE set "shim_path=%NOCK_SOURCE%"
if defined PYTHONPATH set "shim_path=%shim_path%;%PYTHONPATH%"
set "PYTHONPATH=%shim_path%"
set "PYTHONUTF8=1"
set "shim_python=python"
if defined NOCK_PYTHON set "shim_python=%NOCK_PYTHON%"
"%shim_python%" -m nock %*
exit /b %ERRORLEVEL%
