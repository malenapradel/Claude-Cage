# 在同一台 Mac 上管理多台 Cage 虚拟机

使用本分支的 macOS 完整版。点击工作台标题栏的「虚拟机管理」，或用「Cage → 虚拟机管理」（⌘1）。即使虚拟机已停机、工作台还在加载，也可以打开管理窗口。

1. 默认环境对应 `~/.claude-cage/config.json`。「当前」表示这个窗口绑定的本机配置。若以独立的 `CLAUDE_CAGE_CONFIG` 启动，符合条件的当前配置也会显示。
2. 选「新建环境」，输入不重复的名称，点击「保存」。新目录为 `~/.claude-cage-<随机编号>`。点击「初始化」，在对应工作台创建账户、配置自己的代理、选择存储位置并安装。新环境不会复制其他环境的登录信息、代理或共享项目。
3. 选「添加已有环境」可通过系统对话框登记包含有效 `config.json` 的独立 Cage 文件夹。请选择个人主目录下、由自己独占的本机目录（目录权限 700，配置文件 600）。目录之间不能嵌套，不能位于共享项目中。链接、非标准配置文件名、路径过长或无法核验的存储，请继续使用原来的启动方式。不要为导入而搬动磁盘。
4. 列表每 10 秒刷新，也可点顶部刷新按钮。核对名称和八位标识，选择「启动」「停止」「重启」或「进入工作台」。CPU 和内存是配置值，运行中的实际分配可能要重启后才会改变。并行运行时请预留宿主机资源，并给各环境使用不同的代理监听端口。
5. 锁定时点击「解锁」，在对应工作台按原有方式登录。未启动控制服务的环境首次启动时可能需要先解锁，再回列表重试。其他配置会打开独立窗口，标题带对应标识。若窗口已连接 SSH，请在原选择器确认切回本机。出现异常时先刷新，进入目标工作台查看操作详情。

停止或重启会中断目标虚拟机的终端和后台任务。请先保存工作并核对确认框中的标识。确认后若控制器、作业或终端发生变化，操作可能被拒绝，需要重新核对。停止失败时不会继续重启。管理页没有重置或删除磁盘的操作。

## 构建和验证

按[项目构建说明](../../.github/CONTRIBUTING.md#macos-源码构建)准备 Xcode 命令行工具、Go 1.27.3 或更高版本、Node.js 24 和 uv。在仓库根目录运行以下命令。

```sh
bash scripts/build-app.sh
codesign --verify --deep --strict _output/Cage.app
go test -race -run '^TestVMManager' ./internal/workbench
go test ./internal/uilocale
node scripts/check-native-actions.mjs
```

产物为 `_output/Cage.app`，默认使用本机临时签名。该构建命令不会安装到「应用程序」。直接运行应用会使用当前用户的默认配置。要在空白目录试用，可在仓库根目录运行以下命令。

```sh
trial="$(mktemp -d /private/tmp/cage.XXXXXXXX)" &&
env -i HOME="$trial" CFFIXED_USER_HOME="$trial" PATH=/usr/bin:/bin:/usr/sbin:/sbin \
  CLAUDE_CAGE_CONFIG="$trial/.claude-cage/config.json" \
  _output/Cage.app/Contents/MacOS/Cage
```

临时目录只适合查看列表、创建环境和检查首次设置页面。不要在其中保存实际工作、配置真实凭据或安装虚拟机。此方式隔离 Cage 配置目录，系统钥匙串等 macOS 服务仍属于当前登录用户。

## 安全回退

先保存各环境的工作，逐台停止并退出测试版，再打开原安装的 Cage。配置登记表只保存在 `~/.claude-cage/local-vms.json`，旧版不会使用它。请保留登记表、各配置目录及其外置存储，尤其不要把它们作为项目共享给旧版本。需要继续使用独立环境时，仍可用原有 `CLAUDE_CAGE_CONFIG` 指向登记表中该目录的 `config.json`。无需还原或删除磁盘。
