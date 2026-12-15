# 4zpier

## 部署：`pier/deploy`

### 服务描述

```go
svc := deploy.Service{
    Name:  "demo",             // 小写字母、数字、连字符；成为文件名、单元名、pid 文件
    Dir:   "/opt/demo",        // 规范化的绝对路径
    Files: []deploy.File{{Remote: "demo", Local: "/path/to/demo", Mode: 0o755}},
    Env:   map[string]string{"TOKEN": "…"},
    Argv:  []string{"./demo", "--listen", ":8080"},
    Restart: deploy.RestartAlways,
    Manage:  deploy.ManageAuto, // 有 systemd 用 systemd，没有用 nohup
    Health:  &deploy.Health{TCP: "127.0.0.1:8080", Wait: 20 * time.Second},
}
st, err := (&deploy.Deployer{Keys: keys}).Deploy(ctx, host, svc)
```

- `Argv[0]` 是相对路径时必须是 `Files` 之一并带执行位（`./run` 认作文件 `run`）。
- 生成的文件都是 `Dir` 下的点文件：`.NAME.start.sh`（启动脚本）、`.NAME.pid`、`.NAME.log`；
  `Files` 不能以点开头，所以撞不上。
- 校验只有 `Service.validate()` 一处，命令行与外壳接口都调它；值不合法直接报错，不改写。

### 操作

| 调用 | 作用 |
| --- | --- |
| `Probe(ctx, host)` | 问主机是什么（系统、架构、有没有 systemd），同时完成主机指纹检查 |
| `Deploy(ctx, host, svc)` | 让主机跑起这个服务：上传、装托管、启动或重启、等健康检查 |
| `Status(ctx, host, svc)` | 是否在跑、pid、健康检查结果；不改任何东西 |
| `Stop` / `Start` / `Restart` | 经所在的托管方式操作 |
| `Remove(ctx, host, svc, purge)` | 停掉并卸载单元或 pid 文件、启动脚本；`purge` 才删整个目录 |
| `Logs(ctx, host, svc, n)` | 最近 n 行：systemd 读 journal，nohup 读 `.NAME.log` |

### 上传

先比对主机上每个文件的 sha256，只传不同的；传的时候经 SSH 的标准输入流到临时文件，
改权限、原子改名，再读回主机上的摘要核对。不依赖 SFTP 子系统。主机上的文件坏了会被
下一次部署修回。重复部署会收敛。

### 托管

两种方式跑的是同一个启动脚本：进入目录、用单引号安全地导出环境变量、`exec` 成服务
进程。所以环境值不经过 systemd 自己的引号规则，pid 也是服务自己的。

- **systemd**：单元只写 `ExecStart=/bin/sh <Dir>/.NAME.start.sh`。有变化时
  `daemon-reload`、`enable`、`restart`；没有变化只保证它是 `start` 过的。要求 systemd
  而主机没有时报错，不降级。
- **nohup**：`nohup sh 启动脚本` 后台运行，输出进 `.NAME.log`，pid 写进 `.NAME.pid`。
  有变化时先停再起；没有变化且在跑就不动。

### 健康检查

检查在主机上跑，三者给一个：`TCP`（bash 的 `/dev/tcp`，主机上要有 bash）、`HTTP`
（curl 或 wget）、`Exec`（任意命令，退出码 0 为通过）。`Deploy` 起服务后按秒重试到
`Wait`（默认 30 秒，1 秒到 10 分钟）。没过时返回的错误带最后一次的输出，状态里进程
仍然是在跑的。

### 主机信任

`deploy.OpenHostKeys(path)` 打开指纹记录（空路径只存内存）。第一次连接先探测主机指纹
并记录，这一步不交出任何凭据，`Status.Trusted` 为 `new`；之后连接核对记录，不一致返回
`ops.ErrHostKeyChanged`。`Host.Retrust` 用于重装过的机器：忘掉旧记录，按第一次连接处理。
口令与私钥只在内存与传输中；错误信息里没有它们。

### 已知限制

- 只支持 Linux 主机。
- nohup 托管靠 pid 文件判断存活，pid 被别的进程复用会误判为在跑；能用 systemd 就用
  systemd。
- 上传经 SSH 的 exec 通道，速度受单通道限制；大文件以百 MiB 计时需要几分钟。
- 部署不回滚：中途失败时主机上可能已经有新文件而服务还是旧的；再部署一次会收敛。

## 发布：`pier/tunnel`

```go
relay, err := tunnel.ParseRelay("203.0.113.10:18443", "user:pass")
spec := tunnel.Spec{Relay: relay, Forwards: []tunnel.Forward{
    {PublishPort: 18766, Local: "127.0.0.1:18766"},                          // Hub
    {PublishPort: 18095, Local: "127.0.0.1:8080", Bind: "127.0.0.1"},        // 控制台
}}
tun, err := tunnel.Publish(ctx, spec, logf)
host := tun.Host(0)          // 203.0.113.10:18766，客户端拨的地址
status := tun.Status()       // 每个发布端口是否可达
```

- 中继是开了 BIND 的 gost socks5 服务：`4zpier relay` 或 `4zrouter -L 'socks5://u:p@:18443?bind=true'`。
  非 socks5 的中继在 `ParseRelay` 就被拒绝：http 代理没有 BIND，会悄悄转发到中继自己的
  回环地址。
- 引擎是一个 gost 进程（默认找同目录或 PATH 上的 `4zrouter`，`Spec.Bin` 可指定）。每个
  转发一条 `rtcp://[绑定地址]:发布端口/本机地址`，共用一条中继链。`Publish` 起进程、
  退出后按退避重启，并对每个发布端口做可达性探测：发布后记「端口已发布」，丢了记
  「端口不可达」，宽限期内没发布记「端口尚未发布」并指到 `?bind=true`。
- `Bind` 是发布端口在中继上绑定的地址。绑在中继的回环地址上，只有中继自己那台机器
  上的节点够得着，服务不暴露到公网；这种端口本机探测不了，`Status` 里 `Reachable`
  为空，日志说明原因。
- `Spec.Commands()` 给出同样的内容作为 gost 的 `-L`、`-F` 值，命令行的原地发布用它，
  保证两条路走同一套参数。

## agent 工具：`tools` 与 `extension`

`tools.New().Tools()` 返回两个 harness 工具（`core/tool` 接口，参数是 Go 结构体推导的 JSON schema），
`extension.New(extension.Config{})` 把它们装进 `cyber-scan` 的扩展装配；`4zrcin` 的 `cmd/cyber-scan/extensions.go`
已装配。工具调用与其它工具一样走宿主的工具审批模型。

- `pier_deploy`：`action` 为 `deploy`（默认）、`status`、`stop`、`start`、`restart`、`remove`、`logs`、`probe`。
  连接参数是 `host`、`port`、`user`、`password` 或 `key_file`（加 `passphrase`）、`retrust`、`known_hosts`；
  服务参数同 `deploy.Service`（`name`、`dir`、`files` 的 `mode` 写八进制字符串如 `"0755"`、`env`、`argv`、
  `restart`、`manage`、`health` 的 `tcp`/`http`/`exec`/`wait_seconds`）。服务在打开连接前就校验；失败时
  结果里带 `{"ok":false,"error":…,"status":…}`，模型能看到是哪一步失败。主机指纹默认记在
  `~/.4zpier/known-hosts.json`。
- `pier_tunnel`：`action` 为 `publish`（默认）、`status`、`stop`。`publish` 给 `relay`、`auth`、`forwards`
  （每条 `publish_port`、`local`、可选 `bind`）、可选 `bin` 与 `wait_seconds`（默认等 3 秒看探测结果），
  返回 `id` 与每个端口的状态；`status` 看全部或指定的 `id`；`stop` 停掉并移出列表。工具持有的发布在
  扩展关闭（`Close`）时一并停止。

## 命令行

每个命令在标准输出打印一份 JSON，日志走标准错误。

| 命令 | 作用 |
| --- | --- |
| `4zpier relay --listen :18443 --user U --password-env …` | 在本机起中继；必须带凭据，`--insecure` 才允许开放中继 |
| `4zpier publish --relay R:18443 --auth u:p --forward 18095=127.0.0.1:8080[@127.0.0.1]` | 在本进程里把本机端口发布到中继，直到被停止 |
| `4zpier probe --host H` | 主机的系统、架构、有没有 systemd，以及主机指纹是怎么信任的 |
| `4zpier deploy --host H --name demo --dir /opt/demo --file demo=./demo:0755 --env K=V -- demo --listen :8080` | 部署；程序参数写在 `--` 之后 |
| `4zpier status|stop|start|restart --host H --name demo --dir /opt/demo` | 操作已部署的服务 |
| `4zpier remove … [--purge]` | 卸载；`--purge` 连目录一起删 |
| `4zpier logs … [--lines N]` | 最近的日志 |

主机参数：`--host --port --user`；认证用 `--password`、`--password-stdin`（标准输入第一行）、
环境变量 `PIER_SSH_PASSWORD`，或 `--key` 私钥文件。主机指纹记录在 `PIER_KNOWN_HOSTS`
指定的文件，未设置时是用户配置目录下的 `4zpier/known-hosts.json`。健康检查用
`--health-tcp`、`--health-http`、`--health-exec` 之一，`--wait` 是等待时间。
