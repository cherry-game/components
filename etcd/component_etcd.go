// cherryETCD is an etcd-based distributed node discovery component.
// Nodes register through etcd leases and watch detects cluster membership changes.
// After disconnection it reconnects automatically and keeps local settings data during reconnect.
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
	defaultOpTimeout   = 5 // seconds
	defaultRetryWait   = 3 // seconds
	defaultDialTimeout = 1 // seconds
)

// Component is an etcd node discovery component.
type (
	Component struct {
		cdiscovery.ComponentDefault
		etcdConfig
		updateMu sync.Mutex    // serializes local member sync to etcd and registration writes
		started  atomic.Bool   // whether runLoop has been started by OnRunning
		stopped  chan struct{} // closed when runLoop exits; OnStop waits on it for cleanup to finish
	}

	etcdConfig struct {
		prefix        string             // etcd namespace prefix
		config        clientv3.Config    // etcd client config
		ttl           int64              // lease TTL in seconds
		opTimeout     time.Duration      // operation timeout
		retryWait     time.Duration      // reconnect retry interval
		cli           *clientv3.Client   // etcd client (built once at init and reused for the component lifetime)
		ctx           context.Context    // shutdown signal context canceled by OnStop
		cancel        context.CancelFunc // cancel function for ctx
		sessionCtx    context.Context    // lifecycle context of a single etcd session
		sessionCancel context.CancelFunc // cancel function for sessionCtx
		leaseID       atomic.Int64       // currently active lease; set after session is established, cleared on disconnect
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

// Init initializes the component: load config -> build the etcd client.
// The etcd client is built only once here and reused across reconnects.
// runLoop is started by OnRunning so the node registers only after the app is fully started.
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

	// The local member table is the single source of truth for self (consistent with file/nats modes).
	p.ComponentDefault.AddMember(&cproto.Member{
		NodeID:   p.App().NodeID(),
		NodeType: p.App().NodeType(),
		Settings: make(map[string]string),
	})

	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.stopped = make(chan struct{})
}

// UpdateSetting updates a single setting: uses ComponentDefault to update the local member and
// notify local listeners, then syncs to etcd when an active lease exists.
func (p *Component) UpdateSetting(key, value string) {
	p.ComponentDefault.UpdateSetting(key, value)
	p.syncSelfMember()
}

// UpdateSettings updates settings in batch: uses ComponentDefault to update the local member and
// notify local listeners, then syncs to etcd when an active lease exists.
func (p *Component) UpdateSettings(setting map[string]string) {
	p.ComponentDefault.UpdateSettings(setting)
	p.syncSelfMember()
}

// syncSelfMember writes the latest local self member to etcd.
// It writes to etcd only when an active lease exists; without a session it keeps only the local
// copy and waits for the next registerSelf to write the latest member, avoiding keys without a
// lease that never expire.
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

// OnRunning starts runLoop after the application enters the running state.
// runLoop itself handles connecting, registering, watching and reconnecting.
func (p *Component) OnRunning() {
	if p.started.Swap(true) {
		return
	}

	go p.runLoop()
}

// OnStop sends the shutdown signal and waits for runLoop to finish cleanup.
func (p *Component) OnStop() {
	if p.cancel != nil {
		p.cancel()
	}

	if p.started.Load() {
		<-p.stopped
	}
}

// runLoop is the connection maintenance loop that handles all events through one select:
//   - ctx.Done     -> exit
//   - ticker.C     -> periodic check that establishes/reconnects the session
//   - watchChan    -> process cluster member PUT/DELETE events
//   - keepAliveCh  -> keepalive heartbeat closed; clear watchChan and wait for reconnect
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
		// shutdown signal
		case <-p.ctx.Done():
			return
		case <-ticker.C: // periodic check: establish a session if none exists
			if watchChan == nil {
				if p.sessionCtx != nil {
					p.closeSession()
				}

				watchChan, keepAliveCh, err = p.establishSession()
				if err != nil {
					clog.Warnf("[etcd] establish session failed: %v", err)
				}
			}
		case rsp, ok := <-watchChan: // watch events: closed/errored channel marks the session broken; normal events handle PUT/DELETE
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

		// keepalive heartbeat closed; mark the session broken and wait for reconnect
		case _, ok := <-keepAliveCh:
			if !ok {
				clog.Warn("[etcd] keepalive closed, cancel session")
				p.sessionCancel()
				watchChan = nil
				// keepAliveCh is already closed and must be set to nil, otherwise select keeps
				// hitting the closed channel and busy-loops until the next ticker rebuilds the session.
				keepAliveCh = nil
				continue
			}
		}
	}
}

// cleanup runs on process exit: 1) delete the etcd key -> 2) cancel the session -> 3) close the client.
// Delete runs before sessionCancel so the key is removed immediately while the lease is alive.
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

// newClient creates the etcd client and applies the namespace prefix.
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

// establishSession creates an etcd session: grant lease -> register node -> fetch existing members -> return watchChan and keepAliveCh.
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

	// Fetch existing members from etcd (using p.ctx so shutdown can interrupt it promptly).
	// A failure fails the whole session: otherwise Watch would only see later events and this
	// session would miss existing members.
	ctx, cancel := context.WithTimeout(p.ctx, p.opTimeout)
	resp, err := p.cli.Get(ctx, keyPrefix, clientv3.WithPrefix())
	cancel()
	if err != nil {
		p.sessionCancel()
		p.leaseID.Store(0)
		return nil, nil, fmt.Errorf("get existing members: %w", err)
	}

	p.reconcileMembers(resp.Kvs)

	// Start watching from the revision after the member snapshot so changes between Get and Watch
	// are covered and nodes registered/updated in that window are not lost in this session.
	return p.cli.Watch(
		p.sessionCtx,
		keyPrefix,
		clientv3.WithPrefix(),
		clientv3.WithRev(resp.Header.Revision+1),
	), keepAliveCh, nil
}

// closeSession clears the lease record and cancels the session when it disconnects.
func (p *Component) closeSession() {
	p.leaseID.Store(0)
	if p.sessionCancel != nil {
		p.sessionCancel()
	}
}

// grantLease grants a lease from etcd and returns the leaseID and keepalive heartbeat channel.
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

// registerSelf writes the current member under the given lease.
// leaseID is published only after a successful write: the update path uses it to detect an
// active session and avoids using a lease that has not registered yet.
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

// cloneMember deep-copies a member before serialization so it does not share mutable state with the update path.
func cloneMember(member *cproto.Member) *cproto.Member {
	clone := &cproto.Member{
		NodeID:           member.NodeID,
		NodeType:         member.NodeType,
		HeartbeatTimeout: member.HeartbeatTimeout,
		Settings:         make(map[string]string, len(member.Settings)),
	}

	for key, value := range member.Settings {
		clone.Settings[key] = value
	}

	return clone
}

// putMember serializes the member snapshot to etcd bound to the given lease.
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

// applyMember writes a deserialized member into the local member table, ignoring self.
// It updates the entry if present (for settings changes) and adds it otherwise.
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

// addMember deserializes watched node data and adds it to the local member table.
func (p *Component) addMember(data []byte) {
	member := &cproto.Member{}
	if err := jsoniter.Unmarshal(data, member); err != nil {
		return
	}

	p.applyMember(member)
}

// reconcileMembers reconciles the local member table with the etcd snapshot: add/update snapshot
// members and remove non-self local members missing from the snapshot (covering DELETE events lost during reconnect).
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

// removeMember extracts nodeID from the key and removes the local member cache entry.
// DELETE events for this node are ignored by the self guard in RemoveMember.
func (p *Component) removeMember(kv *mvccpb.KeyValue) {
	key := string(kv.Key)
	nodeID := strings.ReplaceAll(key, keyPrefix, "")
	if nodeID == "" {
		clog.Warn("remove member nodeID is empty!")
		return
	}
	p.RemoveMember(nodeID)
}

// RemoveMember ignores the local node: self always stays in the local member table while the
// process is alive; registerSelf rewrites it after the session reconnects.
func (p *Component) RemoveMember(nodeID string) {
	if app := p.App(); app != nil && nodeID == app.NodeID() {
		return
	}
	p.ComponentDefault.RemoveMember(nodeID)
}

// loadConfig loads etcd connection settings from the profile config.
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

// getEndPoints parses the comma-separated etcd endpoint list.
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
