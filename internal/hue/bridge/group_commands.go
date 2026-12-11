package bridge

import (
	"context"
	"errors"
	"slices"

	openhue "github.com/openhue/openhue-go"
)

// groupCommand delivers an explicit power change to the bridge as a single command.
type groupCommand struct {
	group   Group
	state   State
	sceneID string
}

func (c *Client) tryGroupCommand(ctx context.Context, cmd groupCommand, ids []string, tokens map[string]targetAuthority) (bool, error) {
	if err := c.lightLimit.Wait(ctx); err != nil {
		return false, err
	}
	eligible, err := c.groupCommandEligible(ctx, cmd)
	if err != nil || !eligible {
		// If we cannot verify the broadcast footprint, the captured individual
		// targets are still safe to address. No native write has started.
		return false, ctx.Err()
	}
	sent, err := c.targetsSend(ctx, ids, tokens, func() error {
		callCtx, cancel := c.context(ctx)
		defer cancel()
		if cmd.sceneID != "" {
			action := openhue.SceneRecallActionActive
			body := openhue.ScenePut{Recall: &openhue.SceneRecall{Action: &action, Duration: cmd.state.Duration}}
			r, err := c.api.UpdateSceneWithResponse(callCtx, cmd.sceneID, body)
			if err != nil {
				return err
			}
			return checkWrite(r.StatusCode(), r.Body, "scene", cmd.sceneID)
		}
		body := openhue.GroupedLightPut{On: &openhue.On{On: cmd.state.On}}
		if cmd.state.Duration != nil {
			body.Dynamics = &openhue.Dynamics{Duration: cmd.state.Duration}
		}
		r, err := c.api.UpdateGroupedLightWithResponse(callCtx, cmd.group.GroupedID, body)
		if err != nil {
			return err
		}
		return checkWrite(r.StatusCode(), r.Body, "grouped_light", cmd.group.GroupedID)
	})
	if errors.Is(err, ErrSuperseded) {
		// A newer command owns at least one member. Send individually to the remaining members.
		return false, nil
	}
	return sent, err
}

// A group or scene can be edited in the Hue app after lightd captured its catalog.
// Verify the current command footprint before using an endpoint that addresses multiple lamps.
func (c *Client) groupCommandEligible(ctx context.Context, cmd groupCommand) (bool, error) {
	ctx, cancel := c.context(ctx)
	defer cancel()
	if cmd.sceneID == "" {
		groups, err := c.readGroups(ctx)
		if err != nil {
			return false, err
		}
		g := groups[cmd.group.ID]
		return g.GroupedID == cmd.group.GroupedID && slices.Equal(g.Members, cmd.group.Members), nil
	}
	r, err := c.api.GetSceneWithResponse(ctx, cmd.sceneID)
	if err != nil {
		return false, err
	}
	scenes, err := decodeData[openhue.SceneGet](r.StatusCode(), r.Body)
	if err != nil || len(scenes) != 1 {
		return false, err
	}
	scene := scenes[0]
	if scene.Id == nil || *scene.Id != cmd.sceneID || scene.Group == nil || scene.Group.Rid == nil || *scene.Group.Rid != cmd.group.ID ||
		scene.Actions == nil || (scene.AutoDynamic != nil && *scene.AutoDynamic) {
		return false, nil
	}
	targets := make([]string, 0, len(*scene.Actions))
	for _, a := range *scene.Actions {
		if a.Target == nil || a.Target.Rid == nil || a.Target.Rtype == nil || *a.Target.Rtype != "light" ||
			a.Action == nil || a.Action.On == nil || a.Action.On.On == nil || !*a.Action.On.On {
			return false, nil
		}
		targets = append(targets, *a.Target.Rid)
	}
	slices.Sort(targets)
	return slices.Equal(targets, cmd.group.Members), nil
}
