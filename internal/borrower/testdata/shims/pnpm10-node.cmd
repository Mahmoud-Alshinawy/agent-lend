@SETLOCAL
@IF NOT DEFINED NODE_PATH (
  @SET "NODE_PATH=C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\tool-node@file+..+..+..+..+tool-node-1.0.0.tgz\node_modules\tool-node\node_modules;C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\tool-node@file+..+..+..+..+tool-node-1.0.0.tgz\node_modules;C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\node_modules"
) ELSE (
  @SET "NODE_PATH=C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\tool-node@file+..+..+..+..+tool-node-1.0.0.tgz\node_modules\tool-node\node_modules;C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\tool-node@file+..+..+..+..+tool-node-1.0.0.tgz\node_modules;C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\node_modules;%NODE_PATH%"
)
@IF EXIST "%~dp0\node.exe" (
  "%~dp0\node.exe"  "%~dp0\global\5\.pnpm\tool-node@file+..+..+..+..+tool-node-1.0.0.tgz\node_modules\tool-node\bin\tool.js" %*
) ELSE (
  @SET PATHEXT=%PATHEXT:;.JS;=;%
  node  "%~dp0\global\5\.pnpm\tool-node@file+..+..+..+..+tool-node-1.0.0.tgz\node_modules\tool-node\bin\tool.js" %*
)
