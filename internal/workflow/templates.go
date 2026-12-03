package workflow

// Template is a workflow daftpunk ships. Templates are seeded at startup; when a template changes
// in a later build, a new version is added, and tickets keep the version they pinned.
type Template struct {
	Name        string
	Description string
	Phases      []Phase
}

func agent(key, name, taskType, goal string) Phase {
	return Phase{Key: key, Name: name, Type: "agent", TaskType: taskType, Goal: goal}
}

func ciGate(loopTo string) Phase {
	return Phase{Key: "ci", Name: "Continuous integration", Type: "gate",
		Conditions: []Condition{{Type: "github_checks"}},
		OnFailure:  &OnFailure{JumpTo: loopTo, MaxIterations: 3}}
}

func approval(key, name, prompt string) Phase {
	return Phase{Key: key, Name: name, Type: "gate", Conditions: []Condition{{Type: "human_approval", Prompt: prompt}}}
}

var merge = Phase{Key: "merge", Name: "Merge", Type: "action", Action: "merge_pr"}

func validate(loopTo string) Phase {
	p := agent("validate", "Validate", "validator", "Check the change against the objective, success criteria, and acceptance test.")
	p.OnFailure = &OnFailure{JumpTo: loopTo, MaxIterations: 2}
	return p
}

// Templates are the built-in workflows.
var Templates = []Template{
	{
		Name:        "Implement",
		Description: "Plan, implement, wait for continuous integration (looping back to implement on failure), then merge.",
		Phases: []Phase{
			agent("plan", "Plan", "planner", "Read the ticket and the code, and write a short implementation plan."),
			agent("implement", "Implement", "executor", "Make the change in small, mergeable steps and open a pull request."),
			ciGate("implement"),
			merge,
		},
	},
	{
		Name:        "Standard",
		Description: "Plan, implement, validate with a second agent, wait for continuous integration, then merge.",
		Phases: []Phase{
			agent("plan", "Plan", "planner", "Read the ticket and the code, and write a short implementation plan."),
			agent("implement", "Implement", "executor", "Make the change and open a pull request."),
			validate("implement"),
			ciGate("implement"),
			merge,
		},
	},
	{
		Name:        "Fast Track",
		Description: "Implement straight away, wait for continuous integration, then merge. For small, well-understood changes.",
		Phases: []Phase{
			agent("implement", "Implement", "executor", "Make the change and open a pull request."),
			ciGate("implement"),
			merge,
		},
	},
	{
		Name:        "Full Pipeline",
		Description: "Investigate, plan, ask the operator to approve the plan, implement, validate, wait for continuous integration, merge, then deploy.",
		Phases: []Phase{
			agent("investigate", "Investigate", "investigator", "Find out what the ticket really needs and what it touches."),
			agent("plan", "Plan", "planner", "Write an implementation plan from the investigation."),
			approval("approve_plan", "Approve the plan", "Read the plan and approve it before implementation starts."),
			agent("implement", "Implement", "executor", "Implement the approved plan and open a pull request."),
			validate("implement"),
			ciGate("implement"),
			merge,
			agent("deploy", "Deploy", "deployer", "Deploy the merged change and confirm it is healthy."),
		},
	},
	{
		Name:        "Subticket",
		Description: "For a ticket split from a planned parent: implement, validate, wait for continuous integration, then merge.",
		Phases: []Phase{
			agent("implement", "Implement", "executor", "Implement this part of the parent's plan and open a pull request."),
			validate("implement"),
			ciGate("implement"),
			merge,
		},
	},
	{
		Name:        "Triage",
		Description: "Investigate the ticket, then ask the operator what to do with it.",
		Phases: []Phase{
			agent("investigate", "Investigate", "investigator", "Find the cause, the affected code, and a suggested next step."),
			approval("decide", "Decide", "Read the investigation and decide what happens next."),
		},
	},
	{
		Name:        "Generic Task",
		Description: "One agent works the ticket as written.",
		Phases: []Phase{
			agent("work", "Work", "generic", "Do what the ticket asks and report the outcome."),
		},
	},
}
