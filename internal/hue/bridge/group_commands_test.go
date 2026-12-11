package bridge

import (
	"context"
	"encoding/json"
	"testing"
)

func TestNativeGroupWritesAndMemberAcknowledgment(t *testing.T) {
	tests := []struct {
		name, scene, wantID, wantJSON string
		on                            bool
	}{
		{"power off", "", groupedID, `{"dynamics":{"duration":0},"on":{"on":false}}`, false},
		{"scene on", sceneID, sceneID, `{"recall":{"action":"active","duration":0}}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			db := openTestDB(t)
			c := f.client(t, db)
			publish(t, c, db, "group", zoneID, 1)
			ctx := WithDesired(context.Background(), "group", zoneID, 1)
			duration := 0
			s := State{On: &tc.on, Duration: &duration}
			acknowledged := func(want int) {
				t.Helper()
				var got int
				if err := db.QueryRow("SELECT count(*) FROM hue_target_authority_v1 WHERE acknowledged=1").Scan(&got); err != nil || got != want {
					t.Fatalf("acknowledged members = %d, want %d, err=%v", got, want, err)
				}
			}

			f.rejectNative = true
			if err := c.ApplyGroup(ctx, zoneID, s, tc.scene); err == nil {
				t.Fatal("accepted a partial failure from the bridge")
			}
			acknowledged(0)
			f.rejectNative = false
			if err := c.ApplyGroup(ctx, zoneID, s, tc.scene); err != nil {
				t.Fatal(err)
			}
			acknowledged(2)
			if err := c.ApplyGroup(ctx, zoneID, s, tc.scene); err != nil {
				t.Fatal(err)
			}
			if len(f.writes) != 2 {
				t.Fatalf("expected one failed and one successful native write: %v", f.writes)
			}
			for _, w := range f.writes {
				body, err := json.Marshal(w.Body)
				if err != nil || w.ID != tc.wantID || string(body) != tc.wantJSON {
					t.Fatalf("wrong command %s %s: %v", w.ID, body, err)
				}
			}
		})
	}
}

func TestNativeGroupWritesRespectPartialAuthority(t *testing.T) {
	for _, mixed := range []string{"superseded", "acknowledged"} {
		t.Run(mixed, func(t *testing.T) {
			f := newFixture(t)
			db := openTestDB(t)
			c := f.client(t, db)
			publish(t, c, db, "group", zoneID, 1)
			if mixed == "superseded" {
				publish(t, c, db, "light", lightA, 1)
			} else if _, err := db.Exec("UPDATE hue_target_authority_v1 SET acknowledged=1 WHERE light_id=?", lightA); err != nil {
				t.Fatal(err)
			}
			on := true
			ctx := WithDesired(context.Background(), "group", zoneID, 1)
			if err := c.ApplyGroup(ctx, zoneID, State{On: &on}, sceneID); err != nil {
				t.Fatal(err)
			}
			if len(f.writes) != 1 || f.writes[0].ID != lightB {
				t.Fatalf("only the pending member should receive a command: %v", f.writes)
			}
		})
	}
}

func TestChangedMembershipLimitsWriteToOriginalTargets(t *testing.T) {
	const addedLight = "20000000-0000-0000-0000-000000000003"
	for _, scene := range []string{"", sceneID} {
		f := newFixture(t)
		c := f.client(t, nil)
		// After Refresh an external Hue client adds a lamp to both the zone and scene.
		f.groupMembers = append(f.groupMembers, addedLight)
		f.sceneMembers = append(f.sceneMembers, addedLight)
		on := true
		if err := c.ApplyGroup(context.Background(), zoneID, State{On: &on}, scene); err != nil {
			t.Fatal(err)
		}
		if len(f.writes) != 2 || f.writes[0].ID != lightA || f.writes[1].ID != lightB {
			t.Fatalf("scope expanded beyond the captured members: %v", f.writes)
		}
	}
}

func TestMissingLiveSceneUsesCapturedMemberPlan(t *testing.T) {
	f := newFixture(t)
	c := f.client(t, nil)
	f.deletedScene = true
	on := true
	if err := c.ApplyGroup(context.Background(), zoneID, State{On: &on}, sceneID); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 2 || f.writes[0].ID != lightA || f.writes[1].ID != lightB {
		t.Fatalf("expected individual writes from the captured scene: %v", f.writes)
	}
}
