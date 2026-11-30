# v2 Hysteria 2 实例镜像维护

Passim 管理的 Hysteria 2 实例默认在每日 03:00–04:00 UTC（北京时间 11:00–12:00）自动安装官方稳定版。管理员可按实例关闭自动安装、更改窗口，或随时手动检查并确认目标 digest 安装。设置页展示运行版本、镜像、已检查的目标、最后检查时间和更新历史。

更新只接受 Passim 管理的 Hysteria 实例。停用旧实例前，服务须核实旧容器身份，将官方稳定版本解析为不可变镜像引用，拉取并校验候选镜像，验证旧实例连通性。切换须保留配置、认证、证书、发布端口和订阅标识。探测须使用经认证的 Hysteria 客户端验证 IPv4，双栈实例还须验证 IPv6。验证失败时回滚并再次验证，记录须区分已验证恢复与回滚失败。切换中断后须提示检查。

## 实例设置

在所属节点的 Web 界面打开 **Hysteria → 设置 → Hysteria 2 镜像更新**。检查读取上游 GitHub 稳定发行版 `app/v2.x.y`，再读取 Docker Hub 对应标签 `tobyxdd/hysteria:v2.x.y` 的 manifest digest，与当前容器内的二进制版本比对。手动安装确认界面显示的 digest。任务按 digest 拉取并核对本地镜像身份，再切换活动容器。同版本重打包与降级都会暂停。修改应用配置时复用已验证的镜像引用，旧实例使用正在运行的镜像仓库 digest。

调度器每个 UTC 日期在窗口内检查一次，包括从未打开过设置的运行实例。仅对较新的稳定版执行自动安装。入队前验证本机确切的旧容器、旧镜像及回滚条件，并用真实客户端探测旧实例。任务重新验证基线；拉取完成后再次验证原实例的协议连通性及回滚资源，随即在同一把实例锁下检查策略和窗口、开始切换。探测失败、回滚条件不满足或目标 digest 已失败时，设置页显示跳过原因。故障 digest 须显式检查并手动重试。窗口关闭或关闭自动安装会推迟尚未切换的自动尝试。

旧库无维护记录的实例和新实例采用默认策略。已有记录保留原开关和窗口。早期版本把浏览设置产生的默认关闭和主动关闭保存成相同的记录，遇到这类记录时保留关闭。新版单独记录策略来源，打开设置不会改变开关。状态接口返回最近 50 次尝试，SQLite 保留实例历史。

## 连通性与恢复

每轮探测通过 QUIC 使用当前已启用的 `admin` 账号认证，打开 Hysteria TCP 隧道，用实例的统计密钥访问其自身的统计服务，并确认探测账号在线。探测校验 TLS 名称和实例挂载的叶证书。使用受信证书的部署还须通过系统证书链验证。兼容的单栈自签实例可使用挂载证书作为信任锚。单栈探测订阅公布的 IPv4 地址，双栈从订阅域名选取一个 A 地址和一个 AAAA 地址分别探测。[协议规范](https://v2.hysteria.network/docs/developers/Protocol/) · [统计接口](https://v2.hysteria.network/docs/advanced/Traffic-Stats-API/)

初始 QUIC 握手超时可在总期限内重试，每次健康检查最多用 20 秒。认证、证书或隧道响应错误不重试；候选仍须连续完成三轮成功检查。拉取镜像前验证旧实例。候选启动后重新连接三轮，轮间间隔 10 秒，候选验证总限时 90 秒。任何一轮失败即回滚。回滚有独立的 90 秒期限，须核对原容器和镜像，并重新完成连通性探测。实际覆盖范围是从 Passim 进程到已发布 UDP 端口、客户端认证和隧道内 TCP 数据交换。未覆盖隧道内 UDP 数据转发。外部用户网络的路由、通用互联网出口及观察期结束后的故障需由其他监测覆盖。

切换成功后，原容器停留在原容器名加 `-previous-<尝试 ID>` 的名称下。回滚成功后，失败候选停留在 `-candidate-<尝试 ID>` 的名称下。更新历史保留相关对象的 ID。尝试中断或回滚失败后，实例进入人工处理状态，暂停常规写操作。管理员核对两个 Docker ID，若候选占用端口则先停用候选，将确切的原容器恢复为原名并启动，再在设置中点击**验证已恢复的原容器**。若在准备阶段中断，候选 ID 可能尚未入库，可按尝试标签定位。显式卸载实例会清理身份已核实的保留容器。在清理前，保留的镜像和容器持续占用本地磁盘。

## 本地验收

Go 测试 `TestHy2LocalDocker`（标签 `localdocker`）和 `TestHy2DockerLifecycle`（标签 `dockertest`）使用本机 Docker Unix socket，固定 v2.13.0 和 v2.14.0 的镜像 digest，具体值见测试。API 测试通过独立网桥、IPv4 回环发布端口、合成用户名密码和固定发布元数据，先验证手动安装、候选认证失败后恢复、回滚后认证失败及显式卸载时清理保留容器，再验证默认自动安装，并比较订阅内容。独立测试验证真实双栈客户端往返、v2 HTTP 认证回调协议、Docker 双栈绑定，以及策略迁移、显式关闭、前置条件与坏 digest 抑制。本轮验收范围仅限本地环境。

在 `passim/` 下执行两个 Docker 测试，`DOCKER_HOST` 须指向本机 Unix socket。先缓存测试文件中的 v2.13.0 镜像引用。测试会按 digest 拉取目标版本。

```sh
go test ./...
go test -tags=localdocker -count=1 -run '^TestHy2LocalDocker$/^(installed|restored|rollback_failed)$' ./internal/api
go test -tags=localdocker -count=1 -run '^TestHy2LocalDocker$/^automatic$' ./internal/api
go test -tags=dockertest -count=1 -run '^TestHy2DockerLifecycle$' ./internal/docker
```

在仓库根目录执行 Web 验证。

```sh
pnpm --filter web test:run
pnpm --filter web exec tsc -b
pnpm --filter web lint
```

## 实现文件

| 范围 | 仓库路径 |
|---|---|
| 启动与模块 | `passim/cmd/passim/main.go`、`passim/go.mod` |
| 实例维护接口与任务 | `passim/internal/api/` 下的 `hy2_http.go`、`hy2_maintenance.go`、`hy2_probe.go`、`app.go`、`router.go`、`task_handlers.go` |
| 实例、任务与历史存储 | `passim/internal/db/migrations.go`、`queries.go`，`passim/internal/task/queue.go`、`types.go`、`worker.go` |
| 发行、容器与探测 | `passim/internal/hy2release/release.go`、`docker/hy2.go`、`hy2probe/probe.go`、`ssl/domain.go`（后面三项均相对 `passim/internal/`） |
| Go 验证 | `passim/internal/api/hy2_maintenance_test.go`、`hy2_probe_test.go`、`hy2_localdocker_test.go`，`passim/internal/docker/hy2_test.go`、`hy2_docker_test.go`、`hy2_rollback_test.go`，`passim/internal/hy2probe/probe_test.go`、`passim/internal/hy2release/release_test.go` |
| Web | `web/src/features/apps/app-detail-page.tsx`、`app-image-update-settings.tsx`、`app-image-update-settings.test.tsx`，`web/src/lib/api-client.ts`，`web/src/locales/en-US.json`、`zh-CN.json` |
| 规格与索引 | `Doc/specs/hy2-image-update.md`、`hy2-image-update.zh.md`，`Doc/README.md`、`Doc/design/roadmap.md` |
