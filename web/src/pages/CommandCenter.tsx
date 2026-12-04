import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Link } from "react-router-dom";
import { api, unwrap } from "../api/client";
import type { components } from "../api/schema";
import { Badge } from "../components/Badge";
import { Ago } from "../components/Refs";

type PlannerRun = components["schemas"]["PlannerRun"];

const actionText: Record<string, string> = {
  ticket_created: "created a ticket",
  ticket_updated: "updated a ticket",
  work_stream_created: "created a work stream",
  work_stream_updated: "updated a work stream",
};

function RunCard({ r }: { r: PlannerRun }) {
  return (
    <li className="space-y-1 rounded-md border border-white/10 bg-white/[0.02] p-2">
      <div className="flex flex-wrap items-center gap-2 text-[11.5px] text-white/50">
        <Badge value={r.status} />
        <span className="font-mono">{r.model}</span>
        {r.costUsd > 0 && <span>${r.costUsd.toFixed(3)}</span>}
        <Ago at={r.startedAt} />
      </div>
      {r.error && <p className="text-[11.5px] text-red-300/90">{r.error}</p>}
      {r.actions.length === 0 ? (
        <p className="text-[11.5px] text-white/35">No changes to tickets or work streams.</p>
      ) : (
        <ul className="space-y-0.5 text-[12px]">
          {r.actions.map((a) => (
            <li key={a.id} className="flex flex-wrap items-center gap-1.5 text-white/70">
              <span>{actionText[a.kind] ?? a.kind.replaceAll("_", " ")}</span>
              {typeof a.detail.title === "string" && <span className="text-white/90">{a.detail.title}</span>}
              {a.ticketId && (
                <Link to={`/tickets/${a.ticketId}`} className="text-[11px] text-white/40 hover:text-accent">
                  ticket
                </Link>
              )}
            </li>
          ))}
        </ul>
      )}
    </li>
  );
}

// CommandCenterPage is one planning conversation per project. The draft message keeps its own
// state, so live refreshes never clear it.
export function CommandCenterPage() {
  const qc = useQueryClient();
  const [projectId, setProjectId] = useState("");
  const [draft, setDraft] = useState("");
  const projects = useQuery({ queryKey: ["projects", "list"], queryFn: () => unwrap(api.GET("/projects")) });
  const pid = projectId || projects.data?.[0]?.id || "";
  const view = useQuery({
    queryKey: ["planner", pid],
    queryFn: () => unwrap(api.GET("/projects/{projectId}/planner", { params: { path: { projectId: pid } } })),
    enabled: !!pid,
  });
  const send = useMutation({
    mutationFn: () => unwrap(api.POST("/projects/{projectId}/planner/messages", { params: { path: { projectId: pid } }, body: { body: draft } })),
    onSuccess: () => {
      setDraft("");
      qc.invalidateQueries({ queryKey: ["planner"] });
    },
  });
  const v = view.data;

  if (projects.data && projects.data.length === 0) {
    return (
      <div className="panel p-4 text-[13px] text-white/60">
        Follow a GitHub Project in <Link to="/settings" className="text-accent hover:underline">settings</Link> to plan it here.
      </div>
    );
  }
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-baseline gap-2">
        <h1 className="text-[16px] font-semibold text-white/90">Command center</h1>
        <select value={pid} onChange={(e) => setProjectId(e.target.value)} aria-label="Project"
          className="rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/80">
          {projects.data?.map((p) => <option key={p.id} value={p.id}>{p.title}</option>)}
        </select>
        <span className="text-[12px] text-white/40">
          The planner reads the code and plans tickets and work streams. It never implements, and new tickets stay in daftpunk until filing is on.
        </span>
      </div>
      <div className="grid gap-4 lg:grid-cols-[1fr_18rem]">
        <div className="space-y-3">
          <div className="panel max-h-[60vh] space-y-3 overflow-y-auto p-3">
            {v?.messages.length === 0 && <p className="text-[12.5px] text-white/40">Ask the planner to scope some work, split a ticket, or plan a work stream.</p>}
            {v?.messages.map((m) => (
              <div key={m.id} className={m.role === "operator" ? "ml-8" : m.role === "system" ? "" : "mr-8"}>
                <div className="mb-0.5 flex items-center gap-2 text-[11px] text-white/40">
                  <span>{m.role === "operator" ? "You" : m.role === "planner" ? "Planner" : "daftpunk"}</span>
                  <Ago at={m.createdAt} />
                </div>
                <div className={`whitespace-pre-wrap rounded-md px-2.5 py-1.5 text-[12.5px] leading-relaxed ${
                  m.role === "operator" ? "bg-accent/10 text-white/90" : m.role === "system" ? "border border-amber-300/20 text-amber-100/80" : "bg-white/[0.04] text-white/85"}`}>
                  {m.body}
                </div>
              </div>
            ))}
            {v?.busy && <p className="text-[12px] text-white/45"><span className="mr-1.5 inline-block h-1.5 w-1.5 animate-pulse rounded-full bg-accent" />The planner is answering…</p>}
          </div>
          <form className="space-y-1.5" onSubmit={(e) => { e.preventDefault(); send.mutate(); }}>
            <textarea rows={3} value={draft} onChange={(e) => setDraft(e.target.value)}
              placeholder="Message the planner"
              className="w-full resize-y rounded-md border border-white/10 bg-black/30 px-2 py-1.5 text-[12.5px] text-white/85 outline-none placeholder:text-white/25 focus:border-accent/50" />
            <div className="flex items-center gap-2">
              <button className="btn btn-accent" disabled={!draft.trim() || !!v?.busy || send.isPending}>Send</button>
              {v?.busy && <span className="text-[11.5px] text-white/40">One message at a time: wait for the answer.</span>}
              {send.error && <span className="text-[12px] text-red-300">{String(send.error.message)}</span>}
            </div>
          </form>
        </div>
        <div className="space-y-2">
          <div className="label">Planner runs</div>
          {v?.runs.length === 0 && <p className="text-[12px] text-white/35">None yet.</p>}
          <ul className="space-y-2">{[...(v?.runs ?? [])].reverse().map((r) => <RunCard key={r.id} r={r} />)}</ul>
        </div>
      </div>
    </div>
  );
}
