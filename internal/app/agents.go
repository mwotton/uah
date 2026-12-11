package app

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/viktordanov/uah/internal/agents"
	"github.com/viktordanov/uah/internal/config"
	"github.com/viktordanov/uah/internal/models"
	"github.com/viktordanov/uah/internal/session"
)

// Agents are the resolved [agents] settings.
type Agents struct {
	Enabled bool
	// MaxThreads is how many subagents a session keeps open at once.
	MaxThreads int
	// MaxDepth is how deep subagents nest, as configured; newAgents clamps
	// it to agents.MaxDepth (1: children cannot spawn).
	MaxDepth int
	// Model and Effort are the subagents' defaults ("": the parent's).
	Model  string
	Effort string
	// ReviewLimits bound each /review (review_time_limit and the others).
	ReviewLimits agents.ReviewLimits
	// ThinkingSlots limits concurrent in-flight model calls across the engine
	// (0 disables). SlotYieldAfter is the sticky grace period before yielding
	// a slot to a waiting subagent (0: engine default 1s; negative: immediate).
	ThinkingSlots  int
	SlotYieldAfter time.Duration
}

// pickAgents checks the [agents] keys and applies Codex's defaults, and
// the /review limits (pickReviewLimits).
func pickAgents(in Inputs, cfg config.Config) (Agents, error) {
	limits, err := pickReviewLimits(cfg)
	if err != nil {
		return Agents{}, err
	}
	c := cfg.Agents
	a := Agents{
		Enabled: c.Enabled == nil || *c.Enabled, MaxThreads: agents.DefaultMaxThreads, MaxDepth: agents.DefaultMaxDepth,
		Model: c.DefaultSubagentModel, Effort: c.DefaultSubagentReasoningEffort, ReviewLimits: limits,
	}
	if n := c.MaxThreadsValue(); n != nil {
		if *n < 1 {
			return Agents{}, usage(fmt.Errorf("invalid agents.max_concurrent_threads_per_session %d (want 1 or more)", *n))
		}
		a.MaxThreads = *n
	}
	if c.MaxDepth != nil {
		if *c.MaxDepth < 0 {
			return Agents{}, usage(fmt.Errorf("invalid agents.max_depth %d (want 0 or more)", *c.MaxDepth))
		}
		a.MaxDepth = *c.MaxDepth
	}
	if a.Effort != "" && !slices.Contains(session.Efforts, a.Effort) {
		return Agents{}, usage(fmt.Errorf("invalid agents.default_subagent_reasoning_effort %q", a.Effort))
	}
	if in.ThinkingSlotsSet {
		if in.ThinkingSlots < 0 {
			return Agents{}, usage(fmt.Errorf("invalid thinking-slots %d (want 0 or more)", in.ThinkingSlots))
		}
		a.ThinkingSlots = in.ThinkingSlots
	}
	if yieldText := in.SlotYieldAfter; yieldText != "" {
		d, err := time.ParseDuration(yieldText)
		if err != nil || d < 0 {
			return Agents{}, usage(fmt.Errorf("invalid slot_yield_after %q (want a duration >= 0, such as 1s or 0s)", yieldText))
		}
		if d == 0 {
			a.SlotYieldAfter = -1 // explicit immediate yield (distinguished from unset 0)
		} else {
			a.SlotYieldAfter = d
		}
	}

	return a, nil
}

// newAgents builds the subagent manager with the user's and, in a trusted
// workspace, the project's role files, and lets children ask the user when
// [questions] subagents is on. With agents off it offers no tools
// but still answers a resumed session's past calls. Role file warnings
// become notices.
func newAgents(r Resolved, cfg config.Config, workspace string, opts *session.Options, catalog *models.Manager) *agents.Manager {
	depth := r.Agents.MaxDepth
	if !r.Agents.Enabled {
		depth = 0
	}
	if depth > agents.MaxDepth { // subagents never start subagents
		opts.Notices = append(opts.Notices, fmt.Sprintf("agents.max_depth = %d is above %d: subagents never start subagents, so it is %d", depth, agents.MaxDepth, agents.MaxDepth))
		depth = agents.MaxDepth
	}
	var roles []agents.Role
	if depth > 0 {
		dirs := []string{config.AgentsDir()}
		if cfg.Projects[workspace].Trusted {
			dirs = append(dirs, config.ProjectAgentsDir(workspace))
		}
		var warnings []string
		roles, warnings = agents.LoadRoles(dirs...)
		opts.Notices = append(opts.Notices, warnings...)
	}

	// spawn_agent checks a model against the provider's live list, as Codex
	// checks it against its catalog; children run on the root's provider.
	provider := r.Settings.Provider
	validate := func(ctx context.Context, model string) error { return catalog.Validate(ctx, provider, model) }

	return agents.New(agents.Config{
		MaxThreads: r.Agents.MaxThreads, MaxDepth: depth, Model: r.Agents.Model, Effort: r.Agents.Effort,
		ReviewModel: cfg.ReviewModel, ReviewLimits: r.Agents.ReviewLimits, Roles: roles, Validate: validate, MaxWait: r.MaxWait,
		Questions: cfg.SubagentQuestions(),
	})
}
