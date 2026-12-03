// Package roles names every agent role Daftpunk runs. A role picks the built-in prompt from the
// registry (internal/prompts) and, through settings.taskAssignments, the default worker.
package roles

const (
	CodeReviewer       = "review.code_reviewer"
	FeedbackAddresser  = "review.feedback_addresser"
	ReviewConversation = "review.conversation"
	Planner            = "planner.system"
	PlannerTurn        = "planner.turn"
	DispatchGeneric    = "dispatch.generic"
	TaskPlanner        = "dispatch.task.planner"
	TaskDecomposer     = "dispatch.task.decomposer"
	TaskExecutor       = "dispatch.task.executor"
	TaskValidator      = "dispatch.task.validator"
	TaskDeployer       = "dispatch.task.deployer"
	TaskInvestigator   = "dispatch.task.investigator"
	TaskOperator       = "dispatch.task.operator"
	TicketReviewer     = "ticket.reviewer"
	ConflictResolver   = "merge.conflict_resolver"
)

// All lists every role in display order.
var All = []string{
	CodeReviewer, FeedbackAddresser, ReviewConversation,
	Planner, PlannerTurn,
	DispatchGeneric, TaskPlanner, TaskDecomposer, TaskExecutor, TaskValidator,
	TaskDeployer, TaskInvestigator, TaskOperator,
	TicketReviewer, ConflictResolver,
}

// ReadOnly reports whether a role only reads code. Read-only roles run in plan permission mode
// and get a smaller default tool set.
func ReadOnly(role string) bool {
	switch role {
	case TaskExecutor, TaskDeployer, TaskOperator, FeedbackAddresser, ConflictResolver, DispatchGeneric:
		return false
	}
	return true
}
