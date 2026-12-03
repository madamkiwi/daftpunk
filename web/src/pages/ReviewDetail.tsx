import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useParams } from "react-router-dom";
import { api, unwrap, type Review } from "../api/client";
import { Badge } from "../components/Badge";
import { Ago, PRRef, PRTitle, Sha } from "../components/Refs";

function Field({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="space-y-0.5">
      <div className="label">{label}</div>
      <div className="text-[12.5px] text-white/80">{children}</div>
    </div>
  );
}

function Actions({ r }: { r: Review }) {
  const qc = useQueryClient();
  const nav = useNavigate();
  const done = () => qc.invalidateQueries({ queryKey: ["reviews"] });
  const id = r.id;
  const p = { params: { path: { reviewId: id } } };
  const stop = useMutation({ mutationFn: () => unwrap(api.POST("/reviews/{reviewId}/stop", p)), onSuccess: done });
  const resume = useMutation({ mutationFn: () => unwrap(api.POST("/reviews/{reviewId}/resume", p)), onSuccess: done });
  const prioritize = useMutation({ mutationFn: () => unwrap(api.POST("/reviews/{reviewId}/prioritize", p)), onSuccess: done });
  const rerun = useMutation({
    mutationFn: () => unwrap(api.POST("/reviews/{reviewId}/rerun", { ...p, body: { dryRun: true } })),
    onSuccess: (nr) => {
      done();
      nav(`/reviews/${nr.id}`);
    },
  });
  const live = r.status === "queued" || r.status === "waiting_draft" || r.status === "running";
  const err = stop.error || resume.error || prioritize.error || rerun.error;
  return (
    <div className="space-y-1">
      <div className="flex flex-wrap gap-1.5">
        {live && (
          <button className="btn" onClick={() => stop.mutate()} title="Stop it, cancel retries, and block automatic reviews of this pull request">
            Stop
          </button>
        )}
        {(r.status === "queued" || r.status === "waiting_draft") && !r.priority && (
          <button className="btn" onClick={() => prioritize.mutate()} title="Jump the queue, using at most one reviewer above capacity">
            Prioritize
          </button>
        )}
        {(r.status === "stopped" || r.blocked) && (
          <button className="btn" onClick={() => resume.mutate()} title="Lift the block and queue a stopped review again">
            Resume
          </button>
        )}
        {!live && (
          <button className="btn" onClick={() => rerun.mutate()} title="Queue a fresh dry-run review of this pull request">
            Rerun as dry run
          </button>
        )}
      </div>
      {err && <p className="text-[12px] text-red-300">{String(err.message)}</p>}
    </div>
  );
}

function RunInfo({ runId }: { runId: string }) {
  const { data } = useQuery({
    queryKey: ["runs", runId],
    queryFn: () => unwrap(api.GET("/runs/{runId}", { params: { path: { runId } } })),
  });
  if (!data) return null;
  const u = data.usage;
  return (
    <div className="flex flex-wrap gap-x-5 gap-y-1 text-[12px] text-white/55">
      <span>
        model <span className="font-mono text-white/75">{data.model || "default"}</span>
      </span>
      <span>{data.turns ?? 0} turns</span>
      <span>
        cost <span className="font-mono text-white/75">${(data.costUsd ?? 0).toFixed(2)}</span>
      </span>
      {u && (
        <span className="font-mono">
          {u.outputTokens ?? 0} out · {u.cacheReadTokens ?? 0} cache read · {u.cacheWriteTokens ?? 0} cache write
        </span>
      )}
    </div>
  );
}

export function ReviewDetailPage() {
  const { id = "" } = useParams();
  const { data: r, error } = useQuery({
    queryKey: ["reviews", "detail", id],
    queryFn: () => unwrap(api.GET("/reviews/{reviewId}", { params: { path: { reviewId: id } } })),
  });
  if (error) return <p className="text-red-300">{String(error)}</p>;
  if (!r) return <p className="text-white/40">Loading…</p>;
  const posted = r.findings.filter((f) => f.posted).length;
  return (
    <div className="max-w-5xl space-y-4">
      <Link to="/reviews" className="text-[12px] text-white/40 hover:text-accent">
        ← Code reviews
      </Link>
      <div className="panel space-y-3 p-4">
        <div className="space-y-1">
          <h1 className="text-[16px] font-semibold">
            <PRTitle title={r.prTitle ?? ""} url={r.prUrl} />
          </h1>
          <div className="flex flex-wrap items-center gap-2">
            <PRRef owner={r.repoOwner} repo={r.repoName} number={r.prNumber} url={r.prUrl} />
            {r.prAuthor && <span className="text-[12px] text-white/45">by {r.prAuthor}</span>}
            <Badge value={r.status} />
            {r.dryRun && <Badge value="dry run" meaning="neutral" />}
            {r.priority && <Badge value="prioritized" meaning="active" />}
            {r.blocked && <Badge value="blocked" meaning="attention" title="A manual stop blocks automatic reviews of this pull request" />}
          </div>
        </div>
        {r.error && <p className="rounded-md border border-orange-400/30 bg-orange-400/5 px-2 py-1.5 text-[12px] text-orange-200">{r.error}</p>}
        <div className="grid grid-cols-2 gap-4 md:grid-cols-4">
          <Field label="Recommended">
            <Badge value={r.recommendedVerdict || "–"} />
          </Field>
          <Field label="Published">
            {r.published.url ? (
              <a href={r.published.url} target="_blank" rel="noreferrer" className="hover:text-accent">
                <Badge value={r.published.state || r.publishState} /> {r.published.kind}
              </a>
            ) : (
              <Badge value={r.publishState === "none" ? "nothing yet" : r.publishState} meaning={r.publishState === "none" ? "neutral" : undefined} />
            )}
          </Field>
          <Field label="Reviewed commit">
            <Sha sha={r.published.commit || r.headSha || ""} />
          </Field>
          <Field label="Queued">
            <Ago at={r.createdAt} /> · {r.source?.replaceAll("_", " ")} · {r.attempts ?? 0} retries
          </Field>
        </div>
        {r.runId && <RunInfo runId={r.runId} />}
        <Actions r={r} />
      </div>

      {r.summary && (
        <div className="panel p-4">
          <div className="label mb-1">Summary</div>
          <p className="whitespace-pre-wrap text-white/80">{r.summary}</p>
        </div>
      )}

      <div className="panel overflow-hidden">
        <div className="flex items-center justify-between border-b border-white/10 px-4 py-2">
          <span className="label">Findings</span>
          <span className="text-[12px] text-white/40">
            {r.findings.length} found · {posted} posted
          </span>
        </div>
        {r.findings.length === 0 ? (
          <p className="px-4 py-3 text-white/40">{r.status === "succeeded" ? "No findings." : "No findings yet."}</p>
        ) : (
          <ul className="divide-y divide-white/5">
            {r.findings.map((f) => (
              <li key={f.id} className="space-y-1 px-4 py-3">
                <div className="flex flex-wrap items-center gap-2">
                  <Badge value={f.severity} />
                  <span className="font-medium text-white/90">{f.title}</span>
                  <span className="font-mono text-[12px] text-white/45">
                    {f.path}
                    {f.line ? `:${f.line}` : ""}
                  </span>
                  <span className="ml-auto">
                    <Badge value={f.disposition} meaning={f.posted ? "done" : "neutral"} title={f.disposition === "withheld" ? "Not posted: dry run, publishing off, or below the posting policy" : undefined} />
                  </span>
                </div>
                <p className="whitespace-pre-wrap text-white/70">{f.body}</p>
              </li>
            ))}
          </ul>
        )}
      </div>
    </div>
  );
}
