import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { api, unwrap } from "../api/client";
import { Badge } from "../components/Badge";
import { Ago, PRRef, PRTitle } from "../components/Refs";

const filters = ["", "queued", "running", "succeeded", "needs_attention", "failed", "stopped", "skipped"] as const;

// QueueForm keeps its own local state, so a live refresh of the list never clears what is typed.
function QueueForm() {
  const [links, setLinks] = useState("");
  const [dryRun, setDryRun] = useState(true);
  const qc = useQueryClient();
  const nav = useNavigate();
  const queue = useMutation({
    mutationFn: () =>
      unwrap(api.POST("/reviews", { body: { links: links.split(/\s+/).filter(Boolean), dryRun } })),
    onSuccess: (rs) => {
      setLinks("");
      qc.invalidateQueries({ queryKey: ["reviews"] });
      if (rs.length === 1) nav(`/reviews/${rs[0].id}`);
    },
  });
  return (
    <form
      className="panel space-y-2 p-3"
      onSubmit={(e) => {
        e.preventDefault();
        queue.mutate();
      }}
    >
      <label className="label" htmlFor="links">
        Queue reviews
      </label>
      <textarea
        id="links"
        value={links}
        onChange={(e) => setLinks(e.target.value)}
        rows={2}
        placeholder="Paste pull request links or owner/repo#number, one per line"
        className="w-full resize-y rounded-md border border-white/10 bg-black/30 px-2 py-1.5 font-mono text-[12px] text-white/85 outline-none placeholder:text-white/25 focus:border-accent/50"
      />
      <div className="flex items-center gap-3">
        <label className="flex items-center gap-1.5 text-[12px] text-white/70">
          <input type="checkbox" checked={dryRun} onChange={(e) => setDryRun(e.target.checked)} className="accent-[#3ef08f]" />
          Dry run (post nothing)
        </label>
        {!dryRun && (
          <span className="text-[11px] text-amber-200/80">
            Posts under your GitHub name if review publishing is on in settings.
          </span>
        )}
        <button className="btn btn-accent ml-auto" disabled={!links.trim() || queue.isPending}>
          {queue.isPending ? "Queueing…" : "Queue"}
        </button>
      </div>
      {queue.error && <p className="text-[12px] text-red-300">{String(queue.error.message)}</p>}
    </form>
  );
}

export function ReviewsPage() {
  const [status, setStatus] = useState<string>("");
  const { data, error, isLoading } = useQuery({
    queryKey: ["reviews", "list", status],
    queryFn: () => unwrap(api.GET("/reviews", { params: { query: status ? { status, limit: 200 } : { limit: 200 } } })),
  });
  return (
    <div className="space-y-4">
      <div className="flex items-baseline justify-between">
        <h1 className="text-[16px] font-semibold text-white/90">Code reviews</h1>
        <span className="text-[12px] text-white/40">{data ? `${data.length} shown` : ""}</span>
      </div>
      <QueueForm />
      <div className="flex flex-wrap gap-1">
        {filters.map((f) => (
          <button
            key={f || "all"}
            onClick={() => setStatus(f)}
            className={`rounded-md px-2 py-0.5 text-[12px] ${status === f ? "bg-accent/15 text-accent" : "text-white/50 hover:bg-white/5"}`}
          >
            {f ? f.replaceAll("_", " ") : "all"}
          </button>
        ))}
      </div>
      {error && <p className="text-red-300">{String(error)}</p>}
      {isLoading && <p className="text-white/40">Loading…</p>}
      {data && data.length === 0 && <p className="text-white/40">No reviews yet. Paste a pull request link above.</p>}
      {data && data.length > 0 && (
        <div className="panel overflow-x-auto">
          <table className="w-full min-w-[44rem] text-left">
            <thead className="border-b border-white/10 text-[11px] uppercase tracking-wider text-white/35">
              <tr>
                <th className="px-3 py-2 font-medium">Pull request</th>
                <th className="px-3 py-2 font-medium">Status</th>
                <th className="px-3 py-2 font-medium">Recommended</th>
                <th className="px-3 py-2 font-medium">Published</th>
                <th className="px-3 py-2 font-medium">Source</th>
                <th className="px-3 py-2 font-medium">Queued</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {data.map((r) => (
                <tr key={r.id} className="hover:bg-white/[0.03]">
                  <td className="max-w-[28rem] px-3 py-2">
                    <div className="truncate">
                      <PRTitle title={r.prTitle ?? ""} url={r.prUrl} />
                    </div>
                    <div className="flex items-center gap-2">
                      <PRRef owner={r.repoOwner} repo={r.repoName} number={r.prNumber} url={r.prUrl} />
                      <Link to={`/reviews/${r.id}`} className="text-[11px] text-white/40 hover:text-accent">
                        details
                      </Link>
                    </div>
                  </td>
                  <td className="px-3 py-2">
                    <div className="flex flex-wrap gap-1">
                      <Badge value={r.status} />
                      {r.dryRun && <Badge value="dry run" meaning="neutral" />}
                    </div>
                  </td>
                  <td className="px-3 py-2">
                    <Badge value={r.recommendedVerdict ?? ""} />
                  </td>
                  <td className="px-3 py-2">
                    <Badge value={r.publishState === "none" ? "" : r.publishState} />
                  </td>
                  <td className="px-3 py-2 text-[12px] text-white/50">{r.source?.replaceAll("_", " ")}</td>
                  <td className="px-3 py-2">
                    <Ago at={r.createdAt} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}
