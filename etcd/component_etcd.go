// cherryETCD 基于 etcd 的分布式节点发现组件。
// 通过 etcd lease 机制注册节点，利用 watch 感知集群成员变更。
// 断线后自动重连，重连期间保留本地 settings 数据。
package cherryETCD

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cfacade "github.com/cherry-game/cherry/facade"
	clog "github.com/cherry-game/cherry/logger"
	cdiscovery "github.com/cherry-game/cherry/net/discovery"
	cproto "github.com/cherry-game/cherry/net/proto"
	cprofile "github.com/cherry-game/cherry/profile"
	jsoniter "github.com/json-iterator/go"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/namespace"
)

var (
	keyPrefix         = "/cherry/node/"
	registerKeyFormat = keyPrefix + "%s"
)

const (
	defaultOpTimeout   = 5 // 秒
	defaultRetryWait   = 3 // 秒
	defaultDialTimeout = 1 // 秒
)

// Component etcd 节点发现组件
type (
	Component struct {
		cdiscovery.ComponentDefault
		etcdConfig
		updateMu sync.Mutex    // 串行化本地成员同步到 etcd 与注册写入
		started  atomic.Bool   // runLoop 是否已由 OnRunning 启动
		stopped  chan struct{} // runLoop 退出时关闭，OnStop 通过它等待清理完成
	}

	etcdConfig struct {
		prefix        string             // etcd namespace 前缀
		config        clientv3.Config    // etcd 客户端配置
		ttl           int64              // lease TTL（秒）
		opTimeout     time.Duration      // 操作超时
		retryWait     time.Duration      // 断线重试间隔
		cli           *clientv3.Client   // etcd 客户端（初始化时构建，生命周期内不复建）
		ctx           context.Context    // OnStop 停服信号上下文
		cancel        context.CancelFunc // context cancel
		sessionCtx    context.Context    // 单次 etcd session 的生命周期上下文
		sessionCancel context.CancelFunc // session cancel
		leaseID       atomic.Int64       // 当前活跃的 lease，session 建立后赋值，断开后清零
	}
)

// Compile-time check: the etcd component must remain a valid discovery component.
var _ cfacade.IDiscoveryComponent = (*Component)(nil)

func New() *Component {
	return &Component{}
}

func (n *Component) Mode() string {
	return "etcd"
}

// Load 初始化组件：加载配置 → 构建 etcd 客户端。
// etcd 客户端仅在此时构建一次，后续断线重连复用同一连接。
// runLoop 由 OnRunning 启动，确保应用完全启动后再注册节点。
func (p *Component) Init() {
	clusterConfig := cprofile.GetConfig("cluster").GetConfig(p.Mode())
	if clusterConfig.LastError() != nil {
		clog.Fatalf("etcd config not found. err = %v", clusterConfig.LastError())
		return
	}
	p.loadConfig(clusterConfig)

	if err := p.newClient(); err != nil {
		clog.Fatalf("etcd create client failed: %v", err)
		return
	}

	// 本地成员表是 self 的唯一来源（与 file/nats 模式一致）。
	p.ComponentDefault.AddMember(&cproto.Member{
		NodeID:   p.App().NodeID(),
		NodeType: p.App().NodeType(),
		Address:  p.App().RpcAddress(),
		Settings: make(map[string]string),
	})

	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.stopped = make(chan struct{})
}

// UpdateSetting 更新单个 setting：复用 ComponentDefault 更新本地成员并通知本地
// listener，然后在有活跃 lease 时同步到 etcd。
func (p *Component) UpdateSetting(key, value string) {
	p.ComponentDefault.UpdateSetting(key, value)
	p.syncSelfMember()
}

// UpdateSettings 批量更新 settings：复用 ComponentDefault 更新本地成员并通知本地
// listener，然后在有活跃 lease 时同步到 etcd。
func (p *Component) UpdateSettings(setting map[string]string) {
	p.ComponentDefault.UpdateSettings(setting)
	p.syncSelfMember()
}

// syncSelfMember 将最新的本地 self member 写入 etcd。
// 仅当存在活跃 lease 时才写入 etcd；无 session 时只保留本地副本，等下一次
// registerSelf 用最新成员统一写入，避免产生不带 lease、永不自动过期的 key。
func (p *Component) syncSelfMember() {
	p.updateMu.Lock()
	defer p.updateMu.Unlock()

	app := p.App()
	if app == nil {
		return
	}

	member, found := p.GetProtoMember(app.NodeID())
	if !found {
		return
	}

	leaseID := p.leaseID.Load()
	if leaseID == 0 {
		return
	}

	if err := p.putMember(member, clientv3.LeaseID(leaseID)); err != nil {
		clog.Warnf("[etcd] update member failed: %v", err)
	}
}

// OnRunning 在应用进入 running 状态后启动 runLoop。
// runLoop 自身负责建连、注册、watch 与断线重连。
func (p *Component) OnRunning() {
	if p.started.Swap(true) {
		return
	}

	go p.runLoop()
}

// OnStop 发送停服信号，等待 runLoop 完成清理
func (p *Component) OnStop() {
	if p.cancel != nil {
		p.cancel()
	}

	if p.started.Load() {
		<-p.stopped
	}
}

// runLoop 连接维护主循环，通过 select 统一管理所有事件：
//   - ctx.Done     → 退出
//   - ticker.C     → 定时检查并触发 session 建立/重连
//   - watchChan    → 处理集群成员 PUT/DELETE 事件
//   - keepAliveCh  → keepalive 心跳断开，置空 watchChan 等待重连
func (p *Component) runLoop() {
	defer close(p.stopped)
	defer p.cleanup()

	ticker := time.NewTicker(p.retryWait)
	defer ticker.Stop()

	var (
		watchChan   clientv3.WatchChan
		keepAliveCh <-chan *clientv3.LeaseKeepAliveResponse
		err         error
	)

	for {
		select {
		// 停服信号
		case <-p.ctx.Done():
			return
		case <-ticker.C: // 定时巡检：无 session 则建立
			if watchChan == nil {
				if p.sessionCtx != nil {
					p.closeSession()
				}

				watchChan, keepAliveCh, err = p.establishSession()
				if err != nil {
					clog.Warnf("[etcd] establish session failed: %v", err)
				}
			}
		case rsp, ok := <-watchChan: // watch 事件：channel 关闭/出错则标记断开，正常事件处理 PUT/DELETE
			if !ok {
				clog.Warn("[etcd] watch closed, cancel session")
				p.sessionCancel()
				watchChan = nil
				keepAliveCh = nil
				continue
			}
			if err := rsp.Err(); err != nil {
				clog.Warnf("[etcd] watch error: %v, cancel session", err)
				p.sessionCancel()
				watchChan = nil
				keepAliveCh = nil
				continue
			}
			for _, ev := range rsp.Events {
				switch ev.Type {
				case mvccpb.PUT:
					p.addMember(ev.Kv.Value)
				case mvccpb.DELETE:
					p.removeMember(ev.Kv)
				}
			}

		// keepalive 心跳断开，标记 session 断开等待重连
		case _, ok := <-keepAliveCh:
			if !ok {
				clog.Warn("[etcd] keepalive closed, cancel session")
				p.sessionCancel()
				watchChan = nil
				// keepAliveCh 本身已关闭，必须置空，否则 select 会持续命中已关闭
				// 的 channel 形成忙等，直到下一次 ticker 重建会话。
				keepAliveCh = nil
				continue
			}
		}
	}
}

// cleanup 进程退出清理：① 主动删除 etcd key → ② 取消 session → ③ 关闭客户端。
// Delete 在 sessionCancel 之前执行，确保 lease 存活期间 key 被即时移除。
func (p *Component) cleanup() {
	if p.cli != nil {
		key := fmt.Sprintf(registerKeyFormat, p.App().NodeID())
		ctx, cancel := context.WithTimeout(context.Background(), p.opTimeout)
		p.cli.Delete(ctx, key)
		cancel()

		if p.sessionCancel != nil {
			p.sessionCancel()
		}

		p.cli.Close()
	}
}

// newClient 创建 etcd 客户端并挂载 namespace 前缀
func (p *Component) newClient() error {
	cli, err := clientv3.New(p.config)
	if err != nil {
		return err
	}
	cli.KV = namespace.NewKV(cli.KV, p.prefix)
	cli.Watcher = namespace.NewWatcher(cli.Watcher, p.prefix)
	cli.Lease = namespace.NewLease(cli.Lease, p.prefix)
	p.cli = cli
	return nil
}

// establishSession 建立一次 etcd session：申请 lease → 注册节点 → 拉取已有成员 → 返回 watchChan 和 keepAliveCh
func (p *Component) establishSession() (clientv3.WatchChan, <-chan *clientv3.LeaseKeepAliveResponse, error) {
	p.sessionCtx, p.sessionCancel = context.WithCancel(context.Background())

	leaseID, keepAliveCh, err := p.grantLease()
	if err != nil {
		p.sessionCancel()
		return nil, nil, fmt.Errorf("grantLease: %w", err)
	}

	if err := p.registerSelf(leaseID); err != nil {
		p.sessionCancel()
		return nil, nil, fmt.Errorf("register: %w", err)
	}

	clog.Infof("[etcd] session established! [endpoints = %v, leaseID = %d]", p.config.Endpoints, leaseID)

	// 拉取 etcd 中已有成员列表（挂 p.ctx，停服时可及时中断）。
	// 失败则视为会话建立失败：否则 Watch 只能看到后续事件，本次会话会缺少已有成员。
	ctx, cancel := context.WithTimeout(p.ctx, p.opTimeout)
	resp, err := p.cli.Get(ctx, keyPrefix, clientv3.WithPrefix())
	cancel()
	if err != nil {
		p.sessionCancel()
		p.leaseID.Store(0)
		return nil, nil, fmt.Errorf("get existing members: %w", err)
	}

	p.reconcileMembers(resp.Kvs)

	// 从成员快照的下一个 revision 开始 watch，覆盖 Get 与 Watch 之间发生的变更，
	// 避免这个窗口内注册/更新的节点在本会话中丢失。
	return p.cli.Watch(
		p.sessionCtx,
		keyPrefix,
		clientv3.WithPrefix(),
		clientv3.WithRev(resp.Header.Revision+1),
	), keepAliveCh, nil
}

// closeSession 会话断开时：清除 lease 记录 → 取消 session
func (p *Component) closeSession() {
	p.leaseID.Store(0)
	if p.sessionCancel != nil {
		p.sessionCancel()
	}
}

// grantLease 向 etcd 申请 lease，返回 leaseID 和 keepalive 心跳通道
func (p *Component) grantLease() (clientv3.LeaseID, <-chan *clientv3.LeaseKeepAliveResponse, error) {
	ctx, cancel := context.WithTimeout(p.ctx, p.opTimeout)
	resp, err := p.cli.Grant(ctx, p.ttl)
	cancel()
	if err != nil {
		return 0, nil, err
	}

	keepAliveCh, err := p.cli.KeepAlive(p.sessionCtx, resp.ID)
	if err != nil {
		return 0, nil, err
	}

	return resp.ID, keepAliveCh, nil
}

// registerSelf 在指定 lease 下写入当前成员信息。
// leaseID 只在写入成功后发布：更新路径据此判断是否有活跃 session，
// 避免使用一个尚未注册成功的 lease。
func (p *Component) registerSelf(leaseID clientv3.LeaseID) error {
	p.updateMu.Lock()
	defer p.updateMu.Unlock()

	member, found := p.GetProtoMember(p.App().NodeID())
	if !found {
		return fmt.Errorf("self member is missing from the local table")
	}

	if err := p.putMember(member, leaseID); err != nil {
		return err
	}

	p.leaseID.Store(int64(leaseID))
	return nil
}

// cloneMember 深拷贝成员，序列化前使用，避免与更新路径共享可变状态
func cloneMember(member *cproto.Member) *cproto.Member {
	clone := &cproto.Member{
		NodeID:           member.NodeID,
		NodeType:         member.NodeType,
		Address:          member.Address,
		HeartbeatTimeout: member.HeartbeatTimeout,
		Settings:         make(map[string]string, len(member.Settings)),
	}

	for key, value := range member.Settings {
		clone.Settings[key] = value
	}

	return clone
}

// putMember 将成员快照序列化后写入 etcd，绑定指定 lease
func (p *Component) putMember(member *cproto.Member, leaseID clientv3.LeaseID) error {
	if member == nil {
		return fmt.Errorf("member is nil")
	}

	jsonString, err := jsoniter.MarshalToString(cloneMember(member))
	if err != nil {
		return err
	}

	key := fmt.Sprintf(registerKeyFormat, member.NodeID)
	ctx, cancel := context.WithTimeout(p.ctx, p.opTimeout)
	_, err = p.cli.Put(ctx, key, jsonString, clientv3.WithLease(leaseID))
	cancel()
	return err
}

// applyMember 将反序列化后的成员写入本地成员表，忽略 self。
// 已存在则更新（用于 settings 变更场景），不存在则添加。
func (p *Component) applyMember(member *cproto.Member) {
	if member == nil || member.NodeID == "" {
		return
	}

	if p.App().NodeID() == member.NodeID {
		return
	}

	if !p.UpdateMember(member) {
		p.AddMember(member)
	}
}

// addMember 将 watch 到的节点数据反序列化后加入本地成员表。
func (p *Component) addMember(data []byte) {
	member := &cproto.Member{}
	if err := jsoniter.Unmarshal(data, member); err != nil {
		return
	}

	p.applyMember(member)
}

// reconcileMembers 用 etcd 快照校准本地成员表：快照中的成员新增/更新，
// 本地存在但快照中已不存在的非 self 成员移除（覆盖重连期间丢失的 DELETE 事件）。
func (p *Component) reconcileMembers(kvs []*mvccpb.KeyValue) {
	snapshot := make(map[string]struct{}, len(kvs))
	for _, kv := range kvs {
		member := &cproto.Member{}
		if err := jsoniter.Unmarshal(kv.Value, member); err != nil {
			continue
		}
		if member.NodeID == "" {
			continue
		}

		snapshot[member.NodeID] = struct{}{}
		p.applyMember(member)
	}

	selfNodeID := p.App().NodeID()
	for nodeID := range p.Map() {
		if nodeID == selfNodeID {
			continue
		}
		if _, found := snapshot[nodeID]; !found {
			p.RemoveMember(nodeID)
		}
	}
}

// removeMember 从 key 中提取 nodeID，移除本地成员缓存。
// 本节点的 DELETE 事件由 RemoveMember 的 self 保护忽略。
func (p *Component) removeMember(kv *mvccpb.KeyValue) {
	key := string(kv.Key)
	nodeID := strings.ReplaceAll(key, keyPrefix, "")
	if nodeID == "" {
		clog.Warn("remove member nodeID is empty!")
		return
	}
	p.RemoveMember(nodeID)
}

// RemoveMember 忽略本节点：进程存活期间 self 始终保留在本地成员表中，
// 会话重连后 registerSelf 会重新写入。
func (p *Component) RemoveMember(nodeID string) {
	if app := p.App(); app != nil && nodeID == app.NodeID() {
		return
	}
	p.ComponentDefault.RemoveMember(nodeID)
}

// loadConfig 从 profile 配置中加载 etcd 连接参数
func (p *Component) loadConfig(config cfacade.ProfileJSON) {
	p.config = clientv3.Config{
		Logger: clog.DefaultLogger.Desugar(),
	}

	p.config.Endpoints = getEndPoints(config)
	p.config.DialTimeout = config.GetDuration("dial_timeout_second", defaultDialTimeout) * time.Second
	p.config.Username = config.GetString("user")
	p.config.Password = config.GetString("password")

	p.ttl = config.GetInt64("ttl", 3)
	p.prefix = config.GetString("prefix", "cherry")
	p.opTimeout = time.Duration(config.GetInt64("op_timeout", defaultOpTimeout)) * time.Second
	p.retryWait = time.Duration(config.GetInt64("retry_wait", defaultRetryWait)) * time.Second
}

// getEndPoints 解析逗号分隔的 etcd 端点列表
func getEndPoints(config jsoniter.Any) []string {
	str := strings.TrimSpace(config.Get("end_points").ToString())
	if str == "" {
		return nil
	}
	var endpoints []string
	for _, ep := range strings.Split(str, ",") {
		ep = strings.TrimSpace(ep)
		if ep != "" {
			endpoints = append(endpoints, ep)
		}
	}
	return endpoints
}
