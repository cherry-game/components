package cherryETCD

import (
	"testing"

	cfacade "github.com/cherry-game/cherry/facade"
	cproto "github.com/cherry-game/cherry/net/proto"
)

// etcdTestApp 只提供 UpdateSetting 路径用到的 NodeID。
type etcdTestApp struct {
	cfacade.IApplication
}

func (etcdTestApp) NodeID() string { return "node-1" }

// TestUpdateSettingWithoutLease 验证无活跃 lease 时只更新本地成员，
// 不写 etcd（否则会创建不带 lease、永不自动过期的 key），
// 并且 self 以本地成员表为唯一来源。
func TestUpdateSettingWithoutLease(t *testing.T) {
	p := &Component{}
	p.Set(etcdTestApp{})
	p.ComponentDefault.AddMember(&cproto.Member{
		NodeID:   "node-1",
		NodeType: "game",
		Settings: map[string]string{},
	})

	p.UpdateSetting("key", "value")
	p.UpdateSettings(map[string]string{"key2": "value2"})

	stored, ok := p.GetProtoMember("node-1")
	if !ok {
		t.Fatal("self member is missing from the member table")
	}
	if stored.Settings["key"] != "value" {
		t.Fatalf("member table not updated, settings = %v", stored.Settings)
	}
	if stored.Settings["key2"] != "value2" {
		t.Fatalf("member table not updated, settings = %v", stored.Settings)
	}

	// self 不能被移除，否则重连时无法重新注册。
	p.RemoveMember("node-1")
	if _, ok := p.GetProtoMember("node-1"); !ok {
		t.Fatal("self member must not be removed")
	}
}
