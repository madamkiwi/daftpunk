import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Link } from "react-router-dom";
import { api, unwrap } from "../api/client";
import type { components } from "../api/schema";
import { Badge } from "../components/Badge";
import { Ago } from "../components/Refs";

type Health = components["schemas"]["Health"];
const healths: Health[] = ["ON_TRACK", "AT_RISK", "OFF_TRACK", "INACTIVE", "COMPLETE"];
const healthText = (h: string) => h.toLowerCase().replaceAll("_", " ");
const healthMeaning = (h: string) => (h === "ON_TRACK" || h === "COMPLETE" ? "done" : h === "AT_RISK" ? "attention" : h === "OFF_TRACK" ? "failed" : "neutral");

// ReportsPage previews a project's status update from daftpunk's data and posts it when posting is
// on. The health choice and the note keep their own state, so a live refresh never clears them.
export function ReportsPage() {
  const qc = useQueryClient();
  const [projectId, setProjectId] = useState("");
  const [health, setHealth] = useState<Health | "">("");
  const [note, setNote] = useState("");
  const projects = useQuery({ queryKey: ["projects", "list"], queryFn: () => unwrap(api.GET("/projects")) });
  const settings = useQuery({ queryKey: ["settings"], queryFn: () => unwrap(api.GET("/settings")) });
  const pid = projectId || projects.data?.[0]?.id || "";
  const preview = useQuery({
    queryKey: ["tickets", "report-preview", pid],
    queryFn: () => unwrap(api.GET("/projects/{projectId}/reports/preview", { params: { path: { projectId: pid } } })),
    enabled: !!pid,
  });
  const history = useQuery({
    queryKey: ["tickets", "reports", pid],
    queryFn: () => unwrap(api.GET("/projects/{projectId}/reports", { params: { path: { projectId: pid } } })),
    enabled: !!pid,
  });
  const done = () => qc.invalidateQueries({ queryKey: ["tickets"] });
  const post = useMutation({
    mutationFn: () =>
      unwrap(api.POST("/projects/{projectId}/reports", { params: { path: { projectId: pid } }, body: { ...(health ? { health } : {}), note } })),
    onSuccess: () => { setNote(""); setHealth(""); done(); },
  });
  const retry = useMutation({
    mutationFn: (id: string) => unwrap(api.POST("/reports/{reportId}/retry", { params: { path: { reportId: id } } })),
    onSuccess: done,
  });
  const posting = !!settings.data?.settings?.reports?.postStatusUpdates;
  const p = preview.data;

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-baseline gap-2">
        <h1 className="text-[16px] font-semibold text-white/90">Status updates</h1>
        <select value={pid} onChange={(e) => setProjectId(e.target.value)} aria-label="Project"
          className="rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/80">
          {projects.data?.map((x) => <option key={x.id} value={x.id}>{x.title}</option>)}
        </select>
        <span className="text-[12px] text-white/40">Built from daftpunk's data. The preview posts nothing.</span>
      </div>

      {p && (
        <div className="grid gap-4 lg:grid-cols-[1fr_20rem]">
          <div className="panel space-y-3 p-3">
            <div className="flex flex-wrap items-center gap-2 text-[12.5px]">
              <span className="text-white/55">Since</span>
              <span className="text-white/85">{new Date(p.since).toLocaleString()}</span>
              <span className="text-white/55">· suggested</span>
              <Badge value={healthText(p.suggested)} meaning={healthMeaning(p.suggested)} />
              <span className="text-white/45">{p.reason}</span>
            </div>
            {p.sections.map((s) => (
              <div key={s.key} className="space-y-0.5">
                <div className="label">{s.title} ({s.items.length})</div>
                {s.items.length === 0 ? <p className="text-[12px] text-white/30">None.</p> : (
                  <ul className="space-y-0.5 text-[12.5px]">
                    {s.items.slice(0, 15).map((it) => (
                      <li key={s.key + it.ticketId} className="flex flex-wrap items-center gap-1.5">
                        <span className="font-mono text-[11px] text-white/45">{it.ref}</span>
                        {s.key === "feedback" ? <span className="text-white/80">{it.title}</span> : (
                          <Link to={`/tickets/${it.ticketId}`} className="text-white/80 hover:text-accent">{it.title}</Link>
                        )}
                        {it.detail && <span className="text-[11.5px] text-white/40">{it.detail}</span>}
                      </li>
                    ))}
                    {s.items.length > 15 && <li className="text-[11.5px] text-white/35">and {s.items.length - 15} more</li>}
                  </ul>
                )}
              </div>
            ))}
            <div className="space-y-0.5">
              <div className="label">Agent activity</div>
              <p className="text-[12.5px] text-white/70">
                {p.activity.runs === 0 ? "No agent runs." : `${p.activity.runs} runs, $${p.activity.costUsd.toFixed(2)}, ${p.activity.phasesFinished} workflow steps finished.`}
              </p>
            </div>
          </div>

          <div className="space-y-3">
            <div className="panel space-y-2 p-3">
              <div className="label">Post to the GitHub Project</div>
              <select value={health} onChange={(e) => setHealth(e.target.value as Health | "")} aria-label="Health"
                className="w-full rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/80">
                <option value="">Suggested: {healthText(p.suggested)}</option>
                {healths.map((h) => <option key={h} value={h}>{healthText(h)}</option>)}
              </select>
              <textarea rows={3} value={note} onChange={(e) => setNote(e.target.value)} placeholder="Optional note, put at the top"
                className="w-full resize-y rounded-md border border-white/10 bg-black/30 px-2 py-1.5 text-[12px] text-white/85 outline-none placeholder:text-white/25 focus:border-accent/50" />
              <button className="btn btn-accent w-full" disabled={!posting || post.isPending} onClick={() => post.mutate()}>
                {post.isPending ? "Posting…" : "Post status update"}
              </button>
              <p className="text-[11.5px] text-white/45">
                {posting ? "Posts under your GitHub name." : <>Posting is off. Turn it on in <Link to="/settings" className="text-accent hover:underline">settings</Link>.</>}
              </p>
              {post.error && <p className="text-[12px] text-red-300">{String(post.error.message)}</p>}
            </div>
            <div className="space-y-2">
              <div className="label">Posted</div>
              {history.data?.length === 0 && <p className="text-[12px] text-white/35">None yet.</p>}
              <ul className="space-y-2">
                {history.data?.map((r) => (
                  <li key={r.id} className="space-y-1 rounded-md border border-white/10 bg-white/[0.02] p-2 text-[12px]">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <Badge value={r.state} meaning={r.state === "posted" ? "done" : "attention"} />
                      <Badge value={healthText(r.health)} meaning={healthMeaning(r.health)} />
                      <Ago at={r.createdAt} />
                    </div>
                    {r.error && <p className="text-[11.5px] text-red-300/90">{r.error}</p>}
                    {r.state !== "posted" && (
                      <button className="btn" disabled={retry.isPending} onClick={() => retry.mutate(r.id)}>Retry</button>
                    )}
                  </li>
                ))}
              </ul>
              {retry.error && <p className="text-[12px] text-red-300">{String(retry.error.message)}</p>}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
