package modules

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dokzlo13/lightd/internal/hue/bridge"
	lua "github.com/yuin/gopher-lua"
)

func TestDesiredLightSceneReplacesOnlyMemberAppearance(t *testing.T) {
	const target = "20000000-0000-4000-8000-000000000001"
	const peer = "20000000-0000-4000-8000-000000000002"
	const gradient = `{"points":[{"color":{"xy":{"x":0.41,"y":0.32}}},{"color":{"xy":{"x":0.52,"y":0.37}}}]}`
	memberAction := func(id, appearance string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"target":{"rtype":"light","rid":%q},"action":%s}`, id, appearance))
	}
	cool := memberAction(target, `{"on":{"on":false},"color_temperature":{"mirek":241}}`)
	rich := memberAction(target, `{"on":{"on":true},"dimming":{"brightness":35},"color":{"xy":{"x":0.4,"y":0.3}},"effects":{"effect":"candle"},"gradient":`+gradient+`}`)
	other := memberAction(peer, `{"dimming":{"brightness":90},"color_temperature":{"mirek":400}}`)
	scene := func(n int, name string, actions ...json.RawMessage) map[string]any {
		return map[string]any{"id": fmt.Sprintf("30000000-0000-4000-8000-%012d", n), "group": map[string]string{"rtype": "zone", "rid": fixtureGroup}, "metadata": map[string]string{"name": name}, "actions": actions}
	}
	var removed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		data := []any{}
		switch strings.TrimPrefix(r.URL.Path, "/clip/v2/resource/") {
		case "zone":
			kids := []any{map[string]string{"rid": peer, "rtype": "light"}}
			if !removed.Load() {
				kids = append(kids, map[string]string{"rid": target, "rtype": "light"})
			}
			data = append(data, map[string]any{"id": fixtureGroup, "children": kids})
		case "scene":
			data = []any{scene(1, "Rich", other, rich), scene(2, "White", cool, other), scene(3, "Partial", other), scene(4, "Duplicate target", cool, rich), scene(5, "Same", rich), scene(6, "Same", cool)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "errors": []any{}})
	}))
	defer server.Close()
	c, err := bridge.NewWithHTTP(server.URL, "fixture-token", server.Client(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	L, invoker, stores, db := actionFixtureWithBridge(t, c)
	L.SetGlobal("group_id", lua.LString(fixtureGroup))
	L.SetGlobal("light_id", lua.LString(target))
	if err := L.DoString(`local a = require("action")
	a.define("rich", function(ctx)
	    ctx.desired:light(light_id):off():set_transition(480):set_brightness(1):set_scene(group_id,"Rich")
	end)
	a.define("scene", function(ctx,args)
	    ctx.desired:light(light_id):set_scene(group_id,args.scene)
	end)
	a.define("override", function(ctx)
	    ctx.desired:light(light_id):set_scene(group_id,"Rich"):on():set_brightness(12)
	end)`); err != nil {
		t.Fatal(err)
	}
	if err := invoker.Invoke(ctx, "rich", nil, ""); err != nil {
		t.Fatal(err)
	}
	got, _, err := stores.Lights().Get(target)
	if err != nil || got.On == nil || *got.On || got.PowerMode != "enforce" || got.Duration == nil || *got.Duration != 480 ||
		got.Brightness == nil || *got.Brightness != 35 || len(got.Xy) != 2 || got.Xy[0] != 0.4 || got.Xy[1] != 0.3 || got.Effect != "candle" || string(got.Gradient) != gradient {
		t.Fatalf("wrong member appearance, transition or power: %+v, %v", got, err)
	}
	if err := invoker.Invoke(ctx, "scene", map[string]any{"scene": "White"}, ""); err != nil {
		t.Fatal(err)
	}
	got, _, err = stores.Lights().Get(target)
	if err != nil || got.Ct == nil || *got.Ct != 241 || got.Brightness != nil || len(got.Xy) != 0 || got.Effect != "" || len(got.Gradient) != 0 ||
		got.On == nil || *got.On || got.PowerMode != "enforce" || got.Duration == nil || *got.Duration != 480 {
		t.Fatalf("sparse scene left stale fields or changed power/transition: %+v, %v", got, err)
	}
	if err := invoker.Invoke(ctx, "override", nil, ""); err != nil {
		t.Fatal(err)
	}
	got, version, err := stores.Lights().Get(target)
	if err != nil || got.Ct != nil || got.Brightness == nil || *got.Brightness != 12 || got.On == nil || !*got.On {
		t.Fatalf("explicit overrides lost: %+v, %v", got, err)
	}
	for _, name := range []string{"Missing", "Partial", "Duplicate target", "Same"} {
		if err := invoker.Invoke(ctx, "scene", map[string]any{"scene": name}, ""); err == nil {
			t.Fatalf("accepted invalid scene %s", name)
		}
	}
	removed.Store(true)
	if err := invoker.Invoke(ctx, "scene", map[string]any{"scene": "Rich"}, ""); err == nil {
		t.Fatal("accepted a lamp removed from the live group")
	}
	if _, after, err := stores.Lights().Get(target); err != nil || after != version {
		t.Fatalf("invalid scene published: %d → %d, %v", version, after, err)
	}
	var authorityID string
	var count int
	if err := db.QueryRow("SELECT count(*), min(light_id) FROM hue_target_authority_v1").Scan(&count, &authorityID); err != nil || count != 1 || authorityID != target {
		t.Fatalf("unexpected scene authority: count %d, light %s, %v", count, authorityID, err)
	}
}
