package cli

import (
	"context"
	"log/slog"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

type cutRuns struct {
	runs    map[string]db.Run
	started []pipeline.Request
}

func (c *cutRuns) GetRun(_ context.Context, id string) (db.Run, error) { return c.runs[id], nil }
func (c *cutRuns) CutOffBefore(_ context.Context, r db.Run) (bool, error) {
	return r.Ref == "twice", nil
}
func (c *cutRuns) Replaced(_ context.Context, r db.Run) (bool, error) { return r.Ref == "old", nil }
func (c *cutRuns) Start(_ context.Context, req pipeline.Request) (string, error) {
	c.started = append(c.started, req)
	return "new", nil
}

func TestRunsThatWereCutOffStartOver(t *testing.T) {
	step := func(name string) []db.Step { return []db.Step{{Name: name, Status: pipeline.StatusInterrupted}} }
	c := &cutRuns{runs: map[string]db.Run{
		"a": {Project: "shop", Service: "web", Trigger: "push", Ref: "abc", Branch: "main", Repo: "acme/shop", Steps: step(pipeline.StepBuild)},
		"b": {Project: "shop", Service: "web", Ref: "twice", Steps: step(pipeline.StepBuild)},
		"c": {Project: "shop", Service: "web", Ref: "def", Steps: step(pipeline.StepRelease)},               // the agent has it
		"d": {Project: "shop", Service: "web", Ref: "old", Branch: "main", Steps: step(pipeline.StepBuild)}, // main moved on
	}}
	runAgain(t.Context(), c, c, []string{"a", "b", "c", "d"}, slog.New(slog.DiscardHandler))
	// Forced: the commit may be one that a force push went back to.
	if len(c.started) != 1 || !c.started[0].Forced || c.started[0].Ref != "abc" || c.started[0].Repo != "acme/shop" || c.started[0].Branch != "main" {
		t.Fatalf("%+v", c.started)
	}
}
