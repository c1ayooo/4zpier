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
