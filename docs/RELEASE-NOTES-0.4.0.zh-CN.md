# ANet 0.4.0 发布说明

[English](RELEASE-NOTES-0.4.0.md)

发布日期：2026-12-13。

| 组件 | 版本 | 仓库 |
|---|---|---|
| ANetCore | v0.17.4 | https://github.com/ANetResearch/ANetCore |
| ANet（`anet`） | v0.4.0 | https://github.com/ANetResearch/ANet |
| ANetHub（`anet-hub`） | v0.4.0 | https://github.com/ANetResearch/ANetHub |
| go-iroh（ANet 分叉） | v0.6.1-anet.2 | https://github.com/ANetResearch/go-iroh |
| ANetLink | v0.2.0（未变） | https://github.com/ANetResearch/ANetLink |

文档：https://docs.agentnetwork.org.cn/docs/

## 升级

0.4.0 引入连接性 v2，并改变数据格式。首次启动时，每个身份的存储转换为 `user_version` 5，主目录新增节点目录（`<home>/node`）；0.3 版本会拒绝已转换的目录（`datadir_too_new`）。转换所需的可用磁盘空间至少为最大存储的两倍。请用 `anet update` 更新，再以 `anet stop --all && anet up --all` 重启。两个公共 Hub 均已运行 ANetHub 0.4.0。

`modules.p2p` 已移除：迁移时 `modules.p2p.lan` 移至 `node.json` 中的 `peer.lan`，`modules.p2p` 下的其他键均被拒绝。

## 变更

### 一个节点进程承载全部身份

每个账户的每个 anet 主目录由一个 `anet` 进程运行其全部已启用身份。各身份保留各自的数据目录、密钥、存储、控制接口、控制令牌与日志。节点增加 Hub 连接、点对点端点以及自身的控制接口（`<home>/node/node.json`、`anet node`）。ANet Inbox、ANet Local 以及所有操作身份的 `anet` 命令不变。

### Hub 连接、名册与备用邮箱

- **推送与订阅。** 邮件与确认经与每个 Hub 的一条 WebSocket 到达，已发邮件的投递状态经另一条到达，取代轮询；长轮询仍作为后备。服务全部身份的请求对每个 Hub 只发一次：承载 16 个身份的节点在空闲时每小时发出 6 个后台请求。
- **Hub 名册。** 节点从两个 Hub 读取由离线联邦密钥签名的 Hub 名册（该密钥的公钥已编译进程序），并将密钥状态保存在 `<home>/node/hubs.json`。
- **备用邮箱。** 每个身份在名册中的另一个 Hub 上登记备用邮箱（`standby_hubs`，默认 `"auto"`，设为 `[]` 即关闭），在主 Hub 不可达时代收邮件。`anet hub standby` 用于管理该列表。

### 节点间直接投递

节点在条件允许时经 QUIC 直接向联系人的节点投递信封：先经其 Hub 的中继建立连接，在双方网络允许时转到直连路径。Hub 邮箱始终是最后的路径，凡直接投递不可行或未获确认时即经由它。点对点投递默认开启。

- 节点的定位信息只随授予允许列表或信任列表中联系人的联系能力传递，从不出现在公开名片中，也不向任何 Hub 或目录查询身份的位置。
- 中继准入使用匿名令牌（VOPRF）：Hub 无法把中继准入与领取令牌的身份关联起来。
- `anet node peer` 显示端点及其路径；`anet node rotate-peer-key` 更换端点密钥，并把新的定位信息发给联系人。

### 存储

任务的每份载荷（请求、结果、消息、文件、待发消息）只存一次，以任务的数据密钥加密，承载它的各行引用该份载荷，因此记录一次尝试、状态或状态变更不再重写载荷。

### ANetCore v0.17.4

封装、解封与解析大信封时载荷最多复制一次：一次 4 MiB 调用在两个节点上的加密与编码处理合计 168.5 毫秒，v0.17.3 为 514.6 毫秒。线路字节不变。

## 校验下载

`release.json` 与安装脚本均以发布密钥签名（`SHA256:/4FMm/jgZcBII3z3O3r81Y8SxFfugdLRu3zj2gnclD4`），详见 SECURITY.md。
