package cherryETCD

import (
	"fmt"
	"testing"

	cfacade "github.com/cherry-game/cherry/facade"
	cproto "github.com/cherry-game/cherry/net/proto"
	jsoniter "github.com/json-iterator/go"
	"go.etcd.io/etcd/api/v3/mvccpb"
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

// TestUpdateSettingNotifiesLocalListener 验证本地 UpdateSetting/UpdateSettings
// 会触发自身 OnUpdateMember 监听器（此前 ReplaceMember 不通知且 self PUT 被忽略）。
func TestUpdateSettingNotifiesLocalListener(t *testing.T) {
	p := &Component{}
	p.Set(etcdTestApp{})
	p.ComponentDefault.AddMember(&cproto.Member{
		NodeID:   "node-1",
		NodeType: "game",
		Settings: map[string]string{},
	})

	notified := 0
	p.OnUpdateMember(func(member cfacade.IMember) {
		notified++
	})

	p.UpdateSetting("key", "value")
	if notified != 1 {
		t.Fatalf("OnUpdateMember called %d times after UpdateSetting, want 1", notified)
	}
	if member, ok := p.GetMember("node-1"); !ok || member.GetSettings()["key"] != "value" {
		t.Fatal("local member settings were not updated by UpdateSetting")
	}

	p.UpdateSettings(map[string]string{"key2": "value2"})
	if notified != 2 {
		t.Fatalf("OnUpdateMember called %d times after UpdateSettings, want 2", notified)
	}
	if member, ok := p.GetMember("node-1"); !ok || member.GetSettings()["key2"] != "value2" {
		t.Fatal("local member settings were not updated by UpdateSettings")
	}
}

// TestReconcileMembersRemovesStale 验证用 etcd 快照校准本地成员表时会移除
// 快照中已不存在的非 self 成员，并更新/新增快照中的成员。
func TestReconcileMembersRemovesStale(t *testing.T) {
	p := &Component{}
	p.Set(etcdTestApp{})
	p.ComponentDefault.AddMember(&cproto.Member{
		NodeID:   "node-1",
		NodeType: "game",
		Settings: map[string]string{},
	})
	p.ComponentDefault.AddMember(&cproto.Member{NodeID: "stale-1", NodeType: "game"})
	p.ComponentDefault.AddMember(&cproto.Member{NodeID: "keep-1", NodeType: "game", Settings: map[string]string{"state": "old"}})

	makeKV := func(member *cproto.Member) *mvccpb.KeyValue {
		data, err := jsoniter.Marshal(cloneMember(member))
		if err != nil {
			t.Fatalf("marshal member failed: %v", err)
		}
		return &mvccpb.KeyValue{
			Key:   []byte(fmt.Sprintf(registerKeyFormat, member.NodeID)),
			Value: data,
		}
	}

	p.reconcileMembers([]*mvccpb.KeyValue{
		makeKV(&cproto.Member{NodeID: "node-1", NodeType: "game", Settings: map[string]string{}}),
		makeKV(&cproto.Member{NodeID: "keep-1", NodeType: "game", Settings: map[string]string{"state": "new"}}),
		makeKV(&cproto.Member{NodeID: "new-1", NodeType: "gate"}),
	})

	if _, ok := p.GetMember("stale-1"); ok {
		t.Fatal("stale member not in snapshot should be removed")
	}
	if member, ok := p.GetMember("keep-1"); !ok || member.GetSettings()["state"] != "new" {
		t.Fatal("snapshot member should be updated")
	}
	if _, ok := p.GetMember("new-1"); !ok {
		t.Fatal("new snapshot member should be added")
	}
	if _, ok := p.GetMember("node-1"); !ok {
		t.Fatal("self member must be kept")
	}
}
