import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, unwrap, type Phase, type Workflow } from "../api/client";
import { Badge, Hint } from "../components/Badge";
import { Ago } from "../components/Refs";

function kind(p: Phase) {
  if (p.type === "agent") return p.taskType ?? "agent";
  if (p.type === "gate") return (p.conditions ?? []).map((c) => c.type.replaceAll("_", " ")).join(" + ");
  if (p.type === "action" && p.action === "run_command") return `command ${p.command ?? ""}`;
  if (p.type === "action") return p.action?.replaceAll("_", " ") ?? "action";
  return `external ${p.external?.mode ?? ""}`;
}

const typeMeaning = { agent: "progress", gate: "attention", action: "done", external: "neutral" } as const;

function Card({ w }: { w: Workflow }) {
  const qc = useQueryClient();
  const done = () => qc.invalidateQueries({ queryKey: ["workflows"] });
  const copy = useMutation({
    mutationFn: () =>
      unwrap(api.POST("/workflows", { body: { name: `${w.name} (copy ${new Date().toISOString().slice(0, 16).replace("T", " ")})`, description: w.description, phases: w.phases } })),
    onSuccess: done,
  });
  const archive = useMutation({
    mutationFn: () => unwrap(api.PATCH("/workflows/{workflowId}", { params: { path: { workflowId: w.id } }, body: { archived: !w.archived } })),
    onSuccess: done,
  });
  return (
    <li className="panel space-y-2 p-3">
      <div className="flex flex-wrap items-center gap-2">
        <span className="text-[13.5px] font-medium text-white/90">{w.name}</span>
        <span className="text-[11px] text-white/35">version {w.version}</span>
        {w.builtin && <Badge value="template" meaning="neutral" />}
        {w.archived && <Badge value="archived" meaning="neutral" />}
        {w.ticketsPinned > 0 && (
          <Hint text="Tickets keep the version they pinned when the workflow changes.">
            <span className="text-[11px] text-white/45">{w.ticketsPinned} {w.ticketsPinned === 1 ? "ticket" : "tickets"} pinned</span>
          </Hint>
        )}
        <span className="text-[11px] text-white/30">
          changed <Ago at={w.updatedAt} />
        </span>
        <div className="ml-auto flex gap-1.5">
          <button className="btn" disabled={copy.isPending} onClick={() => copy.mutate()} title="Make an editable copy">
            Copy
          </button>
          {!w.builtin && (
            <button className="btn" disabled={archive.isPending} onClick={() => archive.mutate()}>
              {w.archived ? "Unarchive" : "Archive"}
            </button>
          )}
        </div>
      </div>
      {w.description && <p className="text-[12px] text-white/55">{w.description}</p>}
      <ol className="flex flex-wrap items-center gap-1.5">
        {w.phases.map((p, i) => (
          <li key={p.key} className="flex items-center gap-1.5">
            {i > 0 && <span className="text-white/20">→</span>}
            <Hint text={[kind(p), p.goal, p.onFailure ? `on failure, back to ${p.onFailure.jumpTo} at most ${p.onFailure.maxIterations} times` : ""].filter(Boolean).join(" · ")}>
              <span>
                <Badge value={p.name} meaning={typeMeaning[p.type]} />
              </span>
            </Hint>
          </li>
        ))}
      </ol>
      {(copy.error || archive.error) && <p className="text-[12px] text-red-300">{String((copy.error || archive.error)?.message)}</p>}
    </li>
  );
}

export function WorkflowsPage() {
  const list = useQuery({ queryKey: ["workflows", "list", "all"], queryFn: () => unwrap(api.GET("/workflows", { params: { query: { archived: true } } })) });
  return (
    <div className="space-y-4">
      <div className="flex items-baseline justify-between">
        <h1 className="text-[16px] font-semibold text-white/90">Workflows</h1>
        <span className="text-[12px] text-white/40">Templates can be copied; the phase editor arrives in a later pass.</span>
      </div>
      {list.error && <p className="text-red-300">{String(list.error.message)}</p>}
      <ul className="space-y-3">{list.data?.map((w) => <Card key={w.id} w={w} />)}</ul>
    </div>
  );
}
