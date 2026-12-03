import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { useNavigate } from "react-router-dom";
import { api, unwrap } from "../api/client";

const fields = [
  { key: "objective", label: "Abstract", hint: "What the ticket must achieve." },
  { key: "context", label: "Components", hint: "The parts of the system it touches." },
  { key: "before", label: "Before", hint: "How it behaves now." },
  { key: "after", label: "After", hint: "How it should behave." },
  { key: "successCriteria", label: "Success criteria", hint: "How to tell it is done." },
  { key: "acceptanceTest", label: "Acceptance test", hint: "The check a validator runs." },
] as const;

type Draft = Record<(typeof fields)[number]["key"] | "title" | "repo" | "priority", string>;
const empty: Draft = { title: "", repo: "", priority: "P2", objective: "", context: "", before: "", after: "", successCriteria: "", acceptanceTest: "" };

// NewTicketForm creates a ticket in daftpunk. It keeps its own state, so a live refresh never
// clears it. The ticket is filed as an issue only when filing is on in settings.
export function NewTicketForm({ onDone }: { onDone: () => void }) {
  const qc = useQueryClient();
  const nav = useNavigate();
  const [d, setD] = useState<Draft>(empty);
  const [project, setProject] = useState("");
  const projects = useQuery({ queryKey: ["projects", "list"], queryFn: () => unwrap(api.GET("/projects")) });
  const settings = useQuery({ queryKey: ["settings"], queryFn: () => unwrap(api.GET("/settings")) });
  const p = projects.data?.find((x) => x.id === (project || projects.data?.[0]?.id));
  const create = useMutation({
    mutationFn: () =>
      unwrap(api.POST("/projects/{projectId}/tickets", {
        params: { path: { projectId: p?.id ?? "" } },
        body: { ...d, priority: d.priority as "P0" | "P1" | "P2" | "P3", repo: d.repo || undefined },
      })),
    onSuccess: (t) => {
      qc.invalidateQueries({ queryKey: ["tickets"] });
      setD(empty);
      onDone();
      nav(`/tickets/${t.id}`);
    },
  });
  const filing = settings.data?.settings?.github?.fileIssues;
  const input = "w-full rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/85 outline-none placeholder:text-white/25 focus:border-accent/50";
  return (
    <form className="panel space-y-2 p-3" onSubmit={(e) => { e.preventDefault(); create.mutate(); }}>
      <div className="flex flex-wrap items-center gap-2">
        <span className="label">New ticket</span>
        <select value={p?.id ?? ""} onChange={(e) => setProject(e.target.value)} aria-label="Project"
          className="rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/80">
          {projects.data?.map((x) => <option key={x.id} value={x.id}>{x.title}</option>)}
        </select>
        <select value={d.repo} onChange={(e) => setD({ ...d, repo: e.target.value })} aria-label="Repository"
          className="rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/80">
          <option value="">Primary repository</option>
          {p?.repos.map((r) => <option key={`${r.owner}/${r.name}`} value={`${r.owner}/${r.name}`}>{r.owner}/{r.name}</option>)}
        </select>
        <select value={d.priority} onChange={(e) => setD({ ...d, priority: e.target.value })} aria-label="Priority"
          className="rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/80">
          {["P0", "P1", "P2", "P3"].map((x) => <option key={x}>{x}</option>)}
        </select>
      </div>
      <input value={d.title} onChange={(e) => setD({ ...d, title: e.target.value })} placeholder="Title" className={input} />
      <div className="grid gap-2 md:grid-cols-2">
        {fields.map((f) => (
          <label key={f.key} className="space-y-0.5">
            <span className="text-[11.5px] text-white/55">{f.label}</span>
            <textarea rows={2} value={d[f.key]} placeholder={f.hint} onChange={(e) => setD({ ...d, [f.key]: e.target.value })}
              className={`${input} resize-y`} />
          </label>
        ))}
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <button className="btn btn-accent" disabled={!d.title.trim() || !p || create.isPending}>Create ticket</button>
        <button type="button" className="btn" onClick={onDone}>Cancel</button>
        <span className="text-[11.5px] text-white/45">
          {filing ? "It will be filed as an issue under your GitHub name and added to the project." : "Filing is off: it stays in daftpunk until you turn filing on in settings."}
        </span>
      </div>
      {create.error && <p className="text-[12px] text-red-300">{String(create.error.message)}</p>}
    </form>
  );
}
