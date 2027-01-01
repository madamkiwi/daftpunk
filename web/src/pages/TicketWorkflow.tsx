import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { api, unwrap, type PhaseView, type TicketDetail } from "../api/client";
import { Badge, Hint } from "../components/Badge";
import { Ago } from "../components/Refs";

function useTicketStep(id: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (fn: () => Promise<unknown>) => fn(),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["tickets"] });
      qc.invalidateQueries({ queryKey: ["overview"] });
      qc.invalidateQueries({ queryKey: ["workflows", "ticket", id] });
    },
  });
}

function phaseKind(p: PhaseView) {
  if (p.type === "agent") return p.taskType ?? "agent";
  if (p.type === "gate") return (p.conditions ?? []).map((c) => c.type.replaceAll("_", " ")).join(" + ");
  if (p.type === "action" && p.action === "run_command") return `command ${p.command ?? ""}`;
  if (p.type === "action") return p.action?.replaceAll("_", " ") ?? "action";
  return `external ${p.external?.mode ?? ""}`;
}

function needsHook(p: PhaseView) {
  return (p.type === "gate" && (p.conditions ?? []).some((c) => c.type === "webhook")) || (p.type === "external" && p.external?.mode === "callback");
}

// HookInfo shows where an external system sends the signed webhook or callback for this attempt.
function HookInfo({ ticketId, attemptId }: { ticketId: string; attemptId: string }) {
  const [open, setOpen] = useState(false);
  const hook = useQuery({
    queryKey: ["tickets", "hook", attemptId],
    queryFn: () => unwrap(api.GET("/tickets/{ticketId}/attempts/{attemptId}/hook", { params: { path: { ticketId, attemptId } } })),
    enabled: open,
  });
  if (!open) {
    return (
      <button className="text-[11px] text-white/45 hover:text-accent" onClick={() => setOpen(true)}>
        Show the signed hook address
      </button>
    );
  }
  return (
    <div className="space-y-0.5 rounded-md border border-white/10 bg-black/30 p-2 font-mono text-[11px] text-white/65">
      <div>POST {hook.data?.url ?? "…"}</div>
      <div>{hook.data?.header}: sha256=HMAC-SHA256(body, secret)</div>
      <div className="break-all">secret {hook.data?.secret ?? "…"}</div>
    </div>
  );
}

function PhaseRow({ p, i, t, step }: { p: PhaseView; i: number; t: TicketDetail; step: ReturnType<typeof useTicketStep> }) {
  const path = { params: { path: { ticketId: t.id, attemptId: p.attemptId ?? "" } } };
  const canApprove = p.current && p.approvalAsked && p.status === "blocked" && !p.approvedAt;
  const canRetry = p.current && p.status === "failed";
  return (
    <li className={`flex flex-wrap items-start gap-2 px-3 py-2 ${p.current ? "bg-accent/[0.04]" : ""}`}>
      <span className="w-5 pt-0.5 text-right font-mono text-[11px] text-white/30">{i + 1}</span>
      <div className="min-w-[12rem] flex-1 space-y-0.5">
        <div className="flex flex-wrap items-center gap-2">
          <span className={`text-[13px] ${p.current ? "font-medium text-white/95" : "text-white/75"}`}>{p.name}</span>
          <span className="text-[11px] text-white/40">{phaseKind(p)}</span>
          {p.onFailure && (
            <Hint text={`On failure, go back to ${p.onFailure.jumpTo}, at most ${p.onFailure.maxIterations} times; then wait for you.`}>
              <span className="text-[11px] text-white/30">↺ {p.onFailure.jumpTo}</span>
            </Hint>
          )}
        </div>
        {p.goal && <div className="text-[11.5px] text-white/45">{p.goal}</div>}
        {p.approvalAsked && (p.conditions ?? []).find((c) => c.type === "human_approval")?.prompt && (
          <div className="text-[11.5px] text-amber-100/70">{(p.conditions ?? []).find((c) => c.type === "human_approval")?.prompt}</div>
        )}
        {p.skipTo && (
          <div className="text-[11.5px] text-white/40">Exit {p.skipTo.exitCodes.join(", ")} skips to {p.skipTo.phase}.</div>
        )}
        {p.skipReason && <div className="text-[11.5px] text-white/55">{p.skipReason}</div>}
        {p.error && <div className="whitespace-pre-wrap text-[11.5px] text-red-300/90">{p.error}</div>}
        {p.output && (
          <details open={p.status === "succeeded"} className="text-[11.5px] text-white/65">
            <summary className="cursor-pointer text-white/45">What it printed</summary>
            <pre className="mt-1 max-h-96 overflow-auto whitespace-pre-wrap rounded-md border border-white/10 bg-black/30 p-2 font-mono text-[11px]">{p.output}</pre>
          </details>
        )}
        {p.current && p.attemptId && needsHook(p) && <HookInfo ticketId={t.id} attemptId={p.attemptId} />}
        {p.current && t.blockedReason && p.status === "blocked" && <div className="text-[11.5px] text-white/45">{t.blockedReason}</div>}
      </div>
      <div className="flex items-center gap-1.5">
        {p.attempts > 1 && <span className="text-[11px] text-white/35">attempt {p.attempts}</span>}
        <Badge value={p.status} title={p.status === "ready" ? "Ready for a worker. The dispatcher picks it up when dispatch is on for this project." : undefined} />
        {canApprove && (
          <button className="btn btn-accent" disabled={step.isPending}
            onClick={() => step.mutate(() => unwrap(api.POST("/tickets/{ticketId}/attempts/{attemptId}/approve", path)))}>
            Approve
          </button>
        )}
        {canRetry && (
          <button className="btn" disabled={step.isPending}
            onClick={() => step.mutate(() => unwrap(api.POST("/tickets/{ticketId}/attempts/{attemptId}/retry", path)))}>
            Retry
          </button>
        )}
      </div>
    </li>
  );
}

// WorkflowPanel attaches, starts, and follows the ticket's workflow. Nothing here runs Claude
// Code yet: agent phases become ready and wait for the dispatcher.
export function WorkflowPanel({ t }: { t: TicketDetail }) {
  const step = useTicketStep(t.id);
  const [choice, setChoice] = useState("");
  const tw = useQuery({
    queryKey: ["workflows", "ticket", t.id, t.updatedAt],
    queryFn: () => unwrap(api.GET("/tickets/{ticketId}/workflow", { params: { path: { ticketId: t.id } } })),
  });
  const workflows = useQuery({ queryKey: ["workflows", "list"], queryFn: () => unwrap(api.GET("/workflows")) });
  const p = { params: { path: { ticketId: t.id } } };
  const canAttach = t.kind === "issue" && t.state !== "closed" && t.workflowStatus !== "in_progress";

  return (
    <div className="panel space-y-3 p-3">
      <div className="flex flex-wrap items-center gap-2">
        <div className="label">Workflow</div>
        {tw.data && (
          <span className="text-[12.5px] text-white/80">
            {tw.data.name} <span className="text-white/35">version {tw.data.version}</span>
          </span>
        )}
        {t.workflowStatus !== "none" && <Badge value={t.workflowStatus} />}
        <div className="ml-auto flex flex-wrap gap-1.5">
          {t.workflowStatus === "attached" && (
            <Hint text={t.blockedByOpen > 0 ? "It will be refused while a blocking issue is open." : "Start at the first phase."}>
              <button className="btn btn-accent" disabled={step.isPending} onClick={() => step.mutate(() => unwrap(api.POST("/tickets/{ticketId}/start", p)))}>
                Start
              </button>
            </Hint>
          )}
          {t.state !== "closed" ? (
            <>
              <button className="btn" disabled={step.isPending}
                onClick={() => step.mutate(() => unwrap(api.POST("/tickets/{ticketId}/close", { ...p, body: { reason: "completed" } })))}>
                Close as done
              </button>
              <button className="btn" disabled={step.isPending}
                onClick={() => step.mutate(() => unwrap(api.POST("/tickets/{ticketId}/close", { ...p, body: { reason: "not_planned" } })))}>
                Close as not planned
              </button>
            </>
          ) : (
            <button className="btn" disabled={step.isPending} onClick={() => step.mutate(() => unwrap(api.POST("/tickets/{ticketId}/reopen", p)))}>
              Reopen
            </button>
          )}
        </div>
      </div>

      {t.branch && (
        <div className="flex flex-wrap items-center gap-2 text-[11.5px] text-white/50">
          <span>Branch</span>
          <span className="font-mono text-white/75">{t.branch}</span>
          {t.worktreePath && (
            <Hint text="The ticket's worktree. Workers run here, never in your own checkout.">
              <span className="truncate font-mono text-white/35">{t.worktreePath}</span>
            </Hint>
          )}
          {t.prUrl ? (
            <a className="ref" href={t.prUrl} target="_blank" rel="noreferrer">
              pull request #{t.prNumber}
            </a>
          ) : (
            <Badge value="no pull request" meaning="neutral" title="daftpunk opens one when a worker submits and publishing is on." />
          )}
        </div>
      )}
      {t.kind === "draft" && <p className="text-[12px] text-white/45">A draft item has no issue yet, so it cannot have a workflow.</p>}
      {canAttach && (
        <div className="flex flex-wrap items-center gap-1.5">
          <select value={choice} onChange={(e) => setChoice(e.target.value)} aria-label="Workflow"
            className="rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/80">
            <option value="">{t.workflowStatus === "attached" ? "Replace with another workflow…" : "Choose a workflow…"}</option>
            {workflows.data?.filter((w) => !w.archived).map((w) => (
              <option key={w.id} value={w.id}>
                {w.name}
              </option>
            ))}
          </select>
          <button className="btn" disabled={!choice || step.isPending}
            onClick={() => step.mutate(() => unwrap(api.POST("/tickets/{ticketId}/workflow", { ...p, body: { workflowId: choice } })).then(() => setChoice("")))}>
            Attach
          </button>
          {choice && <span className="text-[11.5px] text-white/40">{workflows.data?.find((w) => w.id === choice)?.description}</span>}
        </div>
      )}
      {step.error && <p className="text-[12px] text-red-300">{String(step.error.message)}</p>}

      {tw.data && (
        <ol className="divide-y divide-white/5 rounded-md border border-white/10">
          {tw.data.phases.map((ph, i) => (
            <PhaseRow key={ph.key} p={ph} i={i} t={t} step={step} />
          ))}
        </ol>
      )}
    </div>
  );
}

type Draft = { objective: string; successCriteria: string; acceptanceTest: string; context: string; before: string; after: string };
const contractFields: { key: keyof Draft; label: string; hint: string }[] = [
  { key: "objective", label: "Objective", hint: "What the ticket must achieve." },
  { key: "successCriteria", label: "Success criteria", hint: "How to tell it is done." },
  { key: "acceptanceTest", label: "Acceptance test", hint: "The check a validator runs." },
  { key: "context", label: "Context", hint: "Anything a worker should know." },
  { key: "before", label: "Before", hint: "How it behaves now." },
  { key: "after", label: "After", hint: "How it should behave." },
];

// Contract edits the ticket's local contract. It keeps its own draft and sends only the fields
// that changed, so a live refresh never discards typing and an edit never clears another field.
export function Contract({ t }: { t: TicketDetail }) {
  const qc = useQueryClient();
  const [draft, setDraft] = useState<Partial<Draft>>({});
  const changed = Object.keys(draft).length > 0;
  const save = useMutation({
    mutationFn: () => unwrap(api.PATCH("/tickets/{ticketId}/fields", { params: { path: { ticketId: t.id } }, body: draft })),
    onSuccess: () => {
      setDraft({});
      qc.invalidateQueries({ queryKey: ["tickets"] });
    },
  });
  return (
    <div className="panel space-y-2 p-3">
      <div className="flex items-center gap-2">
        <div className="label">Contract</div>
        <span className="text-[11px] text-white/35">Kept in daftpunk; written back to the issue from stage 9.</span>
      </div>
      <div className="grid gap-2 md:grid-cols-2">
        {contractFields.map((f) => (
          <label key={f.key} className="space-y-0.5">
            <span className="text-[11.5px] text-white/55">{f.label}</span>
            <textarea
              rows={3}
              value={draft[f.key] ?? t[f.key]}
              placeholder={f.hint}
              onChange={(e) => setDraft({ ...draft, [f.key]: e.target.value })}
              className="w-full resize-y rounded-md border border-white/10 bg-black/30 px-2 py-1.5 text-[12px] text-white/85 outline-none placeholder:text-white/25 focus:border-accent/50"
            />
          </label>
        ))}
      </div>
      {changed && (
        <div className="flex gap-1.5">
          <button className="btn btn-accent" disabled={save.isPending} onClick={() => save.mutate()}>
            Save
          </button>
          <button className="btn" onClick={() => setDraft({})}>
            Discard
          </button>
        </div>
      )}
      {save.error && <p className="text-[12px] text-red-300">{String(save.error.message)}</p>}
    </div>
  );
}

const eventText: Record<string, string> = {
  imported: "copied from GitHub",
  state_changed: "state changed",
  closed: "closed",
  reopened: "reopened",
  workflow_attached: "workflow attached",
  workflow_started: "workflow started",
  phase_started: "phase started",
  phase_running: "phase claimed by a worker",
  phase_succeeded: "phase succeeded",
  phase_failed: "phase failed",
  phase_skipped: "phase skipped (not approved)",
  phase_jump: "went back after a failure",
  phase_retried: "phase retried",
  phase_approved: "approved",
  workflow_finished: "workflow finished",
  worker_claimed: "a worker claimed the phase",
  worker_started: "the worker started",
  worker_step: "worker note",
  phase_requeued: "the worker stopped without submitting; queued again",
  escalated: "a worker asked a question",
  answered: "you answered",
  read_only_violation: "a read-only worker changed files",
  pushed: "pushed the branch",
  pull_request_opened: "opened the pull request",
  publish_failed: "publishing failed",
  command_run: "ran one of your commands",
  command_retry: "will run your command again",
  worktree_setup: "ran the repository setup command in the new worktree",
  branch_updated: "brought the branch up to date",
  branch_synced: "brought in new commits from the pull request branch",
  branch_sync_conflict: "new commits on the pull request branch conflict; the worker was told to rebase",
  branch_sync_skipped: "did not bring in new pull request commits because of uncommitted changes",
  review_comments_sent: "sent unresolved review comments back to the worker",
  checks_rerun: "ran cancelled checks again",
  review_comments_answered: "the worker gave a verdict on each review comment",
  review_bot_checks_waived: "passed over the review bot's failing check, since every comment has a verdict",
  conflict_resolved: "conflicts resolved",
  merged: "merged",
  phase_released: "checking again",
  created: "created in daftpunk",
  filed: "filed as an issue",
  filing_failed: "filing failed",
  issue_closed: "commented on the issue and closed it",
  issue_close_failed: "could not close the issue",
};

export function History({ id, updatedAt }: { id: string; updatedAt: string }) {
  const ev = useQuery({
    queryKey: ["tickets", "events", id, updatedAt],
    queryFn: () => unwrap(api.GET("/tickets/{ticketId}/events", { params: { path: { ticketId: id }, query: { limit: 50 } } })),
  });
  return (
    <div className="panel space-y-2 p-3">
      <div className="label">History</div>
      {ev.data?.length === 0 && <p className="text-[12px] text-white/35">Nothing yet.</p>}
      <ul className="space-y-1">
        {ev.data?.map((e) => (
          <li key={e.id} className="flex flex-wrap items-baseline gap-2 text-[12px]">
            <Ago at={e.createdAt} />
            <span className="text-white/75">{eventText[e.kind] ?? e.kind.replaceAll("_", " ")}</span>
            {e.toState && e.fromState !== e.toState && (
              <span className="text-white/45">
                {e.fromState ? `${e.fromState.replaceAll("_", " ")} → ` : ""}
                {e.toState.replaceAll("_", " ")}
              </span>
            )}
            {typeof e.detail.phase === "string" && <span className="font-mono text-[11px] text-white/45">{e.detail.phase}</span>}
            {e.kind === "phase_skipped" && typeof e.detail.command === "string" && (
              <span className="font-mono text-[11px] text-white/45">{e.detail.command} exit {String(e.detail.exitCode)}</span>
            )}
            {typeof e.detail.reason === "string" && <span className="text-white/40">{e.detail.reason}</span>}
            {e.kind === "worktree_setup" && (
              <span className={e.detail.ok ? "text-white/55" : "text-red-300/80"}>
                {e.detail.ok ? "succeeded" : "failed"} in {(Number(e.detail.milliseconds ?? 0) / 1000).toFixed(1)}s
              </span>
            )}
            {typeof e.detail.message === "string" && <span className="text-white/55">{e.detail.message}</span>}
            <span className="text-[11px] text-white/30">by {e.source}</span>
          </li>
        ))}
      </ul>
    </div>
  );
}

// Questions lists what workers asked. An open question has its own answer box with local state,
// so a live refresh never clears an answer being typed. Answering starts the phase again with
// the answer in the worker's brief.
export function Questions({ t }: { t: TicketDetail }) {
  const qc = useQueryClient();
  const [drafts, setDrafts] = useState<Record<string, string>>({});
  const list = useQuery({
    queryKey: ["tickets", "escalations", t.id, t.updatedAt],
    queryFn: () => unwrap(api.GET("/tickets/{ticketId}/escalations", { params: { path: { ticketId: t.id } } })),
  });
  const answer = useMutation({
    mutationFn: (v: { id: string; answer: string }) =>
      unwrap(api.POST("/tickets/{ticketId}/escalations/{escalationId}/answer", {
        params: { path: { ticketId: t.id, escalationId: v.id } }, body: { answer: v.answer } })),
    onSuccess: (_, v) => {
      setDrafts((d) => {
        const n = { ...d };
        delete n[v.id];
        return n;
      });
      qc.invalidateQueries({ queryKey: ["tickets"] });
      qc.invalidateQueries({ queryKey: ["overview"] });
    },
  });
  if (!list.data || list.data.length === 0) return null;
  return (
    <div className="panel space-y-2 p-3">
      <div className="label">Questions from workers</div>
      <ul className="space-y-3">
        {list.data.map((e) => (
          <li key={e.id} className="space-y-1">
            <div className="flex flex-wrap items-center gap-2 text-[11px] text-white/40">
              <span className="font-mono">{e.phase}</span>
              <Ago at={e.askedAt} />
              {e.answeredAt ? <Badge value="answered" meaning="done" /> : <Badge value="waiting for you" meaning="attention" />}
            </div>
            <p className="whitespace-pre-wrap text-[12.5px] text-white/85">{e.question}</p>
            {e.answeredAt ? (
              <p className="whitespace-pre-wrap border-l-2 border-accent/40 pl-2 text-[12.5px] text-white/65">{e.answer}</p>
            ) : (
              <div className="space-y-1">
                <textarea
                  rows={2}
                  value={drafts[e.id] ?? ""}
                  onChange={(ev) => setDrafts({ ...drafts, [e.id]: ev.target.value })}
                  placeholder="Your answer goes into the next attempt's brief."
                  className="w-full resize-y rounded-md border border-white/10 bg-black/30 px-2 py-1.5 text-[12px] text-white/85 outline-none placeholder:text-white/25 focus:border-accent/50"
                />
                <button className="btn btn-accent" disabled={!(drafts[e.id] ?? "").trim() || answer.isPending}
                  onClick={() => answer.mutate({ id: e.id, answer: (drafts[e.id] ?? "").trim() })}>
                  Answer and continue
                </button>
              </div>
            )}
          </li>
        ))}
      </ul>
      {answer.error && <p className="text-[12px] text-red-300">{String(answer.error.message)}</p>}
    </div>
  );
}

// Filing shows where filing a ticket created in daftpunk as an issue stands, with a retry after a
// refusal or an unknown outcome.
export function Filing({ t }: { t: TicketDetail }) {
  const qc = useQueryClient();
  const retry = useMutation({
    mutationFn: () => unwrap(api.POST("/tickets/{ticketId}/file", { params: { path: { ticketId: t.id } } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["tickets"] }),
  });
  if (!t.fileState) return null;
  const text: Record<string, string> = {
    pending: "Waiting to be filed as an issue. Nothing is written until filing is on in settings.",
    filed: "Filed as an issue and added to the project.",
    rejected: "GitHub refused to file it. It is not retried until you ask.",
    unknown: "Filing had an unknown outcome, so it was not repeated. Check the repository, then retry; an issue already filed is found, not filed again.",
  };
  return (
    <div className="panel flex flex-wrap items-center gap-2 p-3 text-[12.5px]">
      <span className="label">Filing</span>
      <Badge value={t.fileState} meaning={t.fileState === "filed" ? "done" : t.fileState === "pending" ? "waiting" : "attention"} />
      <span className="text-white/60">{text[t.fileState]}</span>
      {t.fileError && <span className="w-full text-[11.5px] text-red-300/90">{t.fileError}</span>}
      {(t.fileState === "rejected" || t.fileState === "unknown") && (
        <button className="btn" disabled={retry.isPending} onClick={() => retry.mutate()}>Retry filing</button>
      )}
      {retry.error && <span className="text-[12px] text-red-300">{String(retry.error.message)}</span>}
    </div>
  );
}
