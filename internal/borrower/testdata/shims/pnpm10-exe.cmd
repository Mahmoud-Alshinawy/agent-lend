@SETLOCAL
@IF NOT DEFINED NODE_PATH (
  @SET "NODE_PATH=C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\tool-exe@file+..+..+..+..+tool-exe-1.0.0.tgz\node_modules\tool-exe\node_modules;C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\tool-exe@file+..+..+..+..+tool-exe-1.0.0.tgz\node_modules;C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\node_modules"
) ELSE (
  @SET "NODE_PATH=C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\tool-exe@file+..+..+..+..+tool-exe-1.0.0.tgz\node_modules\tool-exe\node_modules;C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\tool-exe@file+..+..+..+..+tool-exe-1.0.0.tgz\node_modules;C:\Users\me\AppData\Local\pnpm\global\5\.pnpm\node_modules;%NODE_PATH%"
)
@"%~dp0\global\5\.pnpm\tool-exe@file+..+..+..+..+tool-exe-1.0.0.tgz\node_modules\tool-exe\bin\claude.exe"   %*
