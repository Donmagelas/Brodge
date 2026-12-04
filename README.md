# Brodge

在飞书中继续本机 Codex Desktop 会话。基于 cc-connect `dfad19415a38b00b2c5c288610784d1a7eef337f` 二开，保留上游来源与归属，Go module 暂沿用上游路径。

只允许飞书应用创建者使用：可以私聊，也可以在任意已加入机器人的群内真实 @ 它，不设群白名单。不同入口独立绑定；`/bind codex://threads/...` 导入会话，`/list`、`/switch` 只操作该入口的关联会话，`/current` 查询当前绑定。收到消息加表情，任务结束后发送最终答案；图片和附件通过飞书官方 API 收发。Desktop 里的提问随结果以文字发到飞书，回复作为下一条消息进入同一会话。

Codex 的登录、API／网关、模型、技能和权限继续由 Desktop 管理。微信、Windows、Web 外观改版、定时任务和服务商管理不在当前范围。已有绑定的消息经 Desktop 自带的 `codex app-server` 加入该会话的 Codex 队列，再用 `codex://threads/wake/<id>` 让 Desktop 在后台执行，不切换窗口。无绑定的首条消息用 `codex://new?prompt=…` 在 Desktop 填好新聊天，再用 macOS 辅助功能按一次 Cmd+Enter 发送，新会话落在 Desktop 当前选中的项目里，Desktop 会切到前台。创建期间请暂时不要操作 Desktop 的窗口和输入框，页面或焦点变化时 Brodge 不会发送。仅 `/new` 暂缓。

```sh
make build
./Brodge --config config.toml
./scripts/sign-macos.sh --setup # 本机开发签名身份，只初始化一次
make app
```

`build/Brodge.app` 可双击，后台与 Web 一起启动并打开普通浏览器。直接关闭网页不会停止后台；Web 的“关闭 Brodge”按钮停止后台，浏览器允许时同时关闭标签，否则显示已退出。重复双击会复用后台并重开管理页。没有登录自启动或额外后台服务安装。

本机沿用现有配置打包：`./scripts/package-macos.sh /绝对路径/config.toml`。该包只保存配置文件路径，不把应用凭据打进包内。首次读取文稿目录中的已有配置时，macOS 可能请求文件访问权限。

Mac 打包复用固定签名证书，禁止临时签名回退。`sign-macos.sh --setup` 把专用证书、私钥钥匙串及其解锁材料保存在 `~/Library/Application Support/Brodge/signing`，目录仅当前用户可访问；证书仅在当前用户的代码签名策略下受信任，不修改系统或 TLS 信任。请保留并私下备份整个签名目录，不上传仓库。普通重建不会重新生成证书；缺失、损坏或意外换证会停止打包。应用运行时拒绝覆盖，打包／签名失败保留旧包。

从此前临时签名迁移时，需要重新授权一次辅助功能；Web 显示当前程序实际读到的授权状态。后续版本使用相同证书和应用标识，签名身份保持稳定。对外发行可显式设置 `BRODGE_CODESIGN_IDENTITY` 使用自己的 Apple 签名身份；这份本机开发证书不代替发行签名或公证。

如果迁移后系统开关已开启、Web 仍显示未允许，先退出 Brodge 和系统设置，再执行 `tccutil reset Accessibility local.brodge.desktop`，然后在辅助功能中重新添加实际运行的 `Brodge.app`。该命令只清除 Brodge 的旧辅助功能记录；正常更新不需要执行，也不会由打包脚本自动执行。

首次自动创建需要在系统设置中允许 Brodge 的辅助功能权限，当前适配 Desktop 26.1123.91003。明确尚未发送的失败可以在 Web 重试。会话 ID 由 Brodge 自动取得：从创建前保存的会话索引中找出新会话并核对首轮内容，无需填写链接。无法唯一确认时继续核对，不自动重发首条消息；发送 10 分钟后仍找不到时允许重试，但首条消息可能已经执行过。

群图文可在同一条消息内 @ 并放入图片；独立图片／文件先发送，再引用该消息并 @ 机器人。引用资源只读取同一聊天中创建者或当前机器人发出的附件。以下为旧 IPC 版本的实测结论：群图片、PDF、Word 与 Excel 收发已实测，首条图片自动新建通过；首条 PDF 经重试完成新建和输入，网关 401 后按用户要求换绑，读取与原文件回传补测通过，详见实施记录。队列传输下带附件的自动新建还没有实测。

附件缓存由现有 worker 每小时检查，只删除超过 24 小时且没有任何持久记录引用的孤立文件；已完成会话引用的附件也保留，供后续追问使用。

不带参数时，Brodge 自己的配置和状态放在 `~/Library/Application Support/Brodge`。新安装可以在 Web 扫码、私聊配对并启用机器人；已有配置用 `--config` 显式沿用。`--no-browser` 可只启动后台。Web 默认地址 `http://127.0.0.1:18789`，自动启动使用一次性登录码，管理 API 仍需认证。

当前仅 macOS，源码见 https://github.com/Donmagelas/Brodge 。源码构建需要 Go 1.25、Node.js 和 Xcode Command Line Tools（用于应用打开／重开的原生事件支持）。配置示例见 [config.example.toml](config.example.toml)。实施状态、测试证据和真实联调缺口见 [implementation.md](docs/changes/im-conversations-media/implementation.md)。
