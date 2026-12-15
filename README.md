# 4zpier

4zrcin 的「栈桥」：把服务部署到远端主机上跑起来，并把两端连通。两块能力都是通用积木，
平台自己用，agent 也能当工具调。

当前提供两块能力：

- `pier/deploy`：经 SSH 把一个服务部署到 Linux 主机。上传只传有差异的文件，装启动脚本
  与托管（有 systemd 用 systemd，没有用 nohup），等服务通过健康检查，之后能查状态、
  启停、卸载、看日志。
- `pier/tunnel`：经中继把本机端口发布出去，让够不着本机的机器也能访问；`cmd/4zpier`
  自己就能起中继。

两者都有命令行（`4zpier deploy|relay|publish|…`，标准输出一份 JSON），也可当库用。

## 在 4zrcin 里的位置

- 外壳 [4zrcin](https://github.com/c1ayooo/4zrcin) 把它当库用，在它上面做一键部署远程节点。
- 伴生模块经 `go.mod` 的 `replace` 指向同级检出（`../4zops`、`../4zrouter`、
  `../cyber-harness`），缺任何一个都编不过。

## 目录结构

```text
pier/
  deploy/     SSH 部署：服务描述与校验、主机指纹信任、上传与摘要核对、
              systemd 与 nohup 托管、健康检查、启停卸载与日志
  tunnel/     发布：中继与转发的描述、引擎子进程的监督、发布端口的探测
  gostcmd/    在本进程里跑 gost（中继或发布），注册全部 gost 组件
tools/        agent 工具：pier_deploy（SSH 部署与运维）、pier_tunnel（发布端口与状态、停止）
extension/    把这两个工具装进 harness 会话（cyber-scan 的扩展装配用它）
cmd/4zpier/   命令行
docs/         接口与已知限制
```

## 构建与测试

```sh
go build ./...
go vet ./...
go test ./...
go test -race ./...
```

测试在回环里起真的 SSH 服务端，把每条命令放进临时沙箱真跑：nohup 托管起真实进程，
systemd 由沙箱里的假命令记录调用。发布测试在本进程里起真的 gost 中继、在子进程里起
真的引擎。不需要外部主机，不使用任何真实凭据。

## 文档

- [docs/4zpier.md](docs/4zpier.md) — 接口、主机信任、托管方式、健康检查与已知限制
- [AGENTS.md](AGENTS.md) — 给编码 agent 的硬规则

## 许可

本仓不带 LICENSE 文件，随 4zrcin 以 AGPL-3.0 发布。SSH 拨号与主机指纹校验来自伴生模块
4zops 的 `ops` 包（同一作者）。
