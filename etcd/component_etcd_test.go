package cherryETCD

import (
	"fmt"
	cfacade "github.com/cherry-game/cherry/facade"
	cproto "github.com/cherry-game/cherry/net/proto"
	jsoniter "github.com/json-iterator/go"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"testing"
)

// etcdTestApp only provides the NodeID used by the UpdateSetting path.
type etcdTestApp struct {
	cfacade.IApplication
}

func (etcdTestApp) NodeID() string { return "node-1" }

// TestUpdateSettingWithoutLease verifies that without an active lease only the local member is
// updated and etcd is not written (which would create a key without a lease that never expires),
// and that self comes solely from the local member table.
func TestUpdateSettingWithoutLease(t *testing.T) {
	p := &Component{}
	p.SetApp(etcdTestApp{})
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

	// self must not be removed, otherwise it cannot re-register on reconnect.
	p.RemoveMember("node-1")
	if _, ok := p.GetProtoMember("node-1"); !ok {
		t.Fatal("self member must not be removed")
	}
}

// TestUpdateSettingNotifiesLocalListener verifies that local UpdateSetting/UpdateSettings trigger
// the local OnUpdateMember listeners (previously ReplaceMember did not notify and self PUT was ignored).
func TestUpdateSettingNotifiesLocalListener(t *testing.T) {
	p := &Component{}
	p.SetApp(etcdTestApp{})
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

// TestReconcileMembersRemovesStale verifies that reconciling the local member table with the etcd
// snapshot removes non-self members missing from the snapshot and updates/adds snapshot members.
func TestReconcileMembersRemovesStale(t *testing.T) {
	p := &Component{}
	p.SetApp(etcdTestApp{})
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
