import { useQuery } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { api, unwrap, type OverviewReview } from "../api/client";
import { Badge } from "./Badge";
import { Ago } from "./Refs";

// The global tray, the same on every page. In flight means a live process or a running review;
// queued reviews are waiting, not active.
export function useOverview() {
  return useQuery({ queryKey: ["overview"], queryFn: () => unwrap(api.GET("/overview")) });
}

function Section({ title, count, children }: { title: string; count: number; children: React.ReactNode }) {
  return (
    <section className="space-y-1.5">
      <div className="flex items-center justify-between">
        <h3 className="label">{title}</h3>
        <span className="font-mono text-[11px] text-white/35">{count}</span>
      </div>
      {count === 0 ? <p className="text-[12px] text-white/30">Nothing here.</p> : children}
    </section>
  );
}

function ReviewRow({ r }: { r: OverviewReview }) {
  return (
    <Link to={`/reviews/${r.id}`} className="block rounded-md border border-white/5 bg-white/[0.02] px-2 py-1.5 hover:border-white/20">
      <div className="flex items-center justify-between gap-2">
        <span className="truncate font-mono text-[11px] text-white/60">
          {r.repoName}#{r.prNumber}
        </span>
        <Badge value={r.status} />
      </div>
      <div className="truncate text-[12px] text-white/80">{r.prTitle || r.prUrl}</div>
      {r.error && <div className="truncate text-[11px] text-orange-300/80">{r.error}</div>}
    </Link>
  );
}

export function Tray() {
  const { data, error } = useOverview();
  if (error) return <p className="text-[12px] text-red-300">{String(error)}</p>;
  if (!data) return <p className="text-[12px] text-white/30">Loading…</p>;
  const f = data.inFlight;
  const n = data.needsAttention;
  return (
    <div className="space-y-5">
      <Section title="In flight" count={f.runs.length + f.reviews.length + f.tickets.length + f.phases.length}>
        {f.runs.map((r) => (
          <div key={r.id} className="rounded-md border border-white/5 bg-white/[0.02] px-2 py-1.5">
            <div className="flex items-center justify-between gap-2">
              <span className="text-[12px] text-white/80">{r.kind} run</span>
              <Badge value={r.quiet ? "quiet" : r.status} meaning={r.quiet ? "neutral" : undefined} title="Quiet means no output for two minutes; it is not hung." />
            </div>
            <div className="truncate font-mono text-[11px] text-white/45">{r.subject}</div>
            <div className="text-[11px] text-white/40">
              {r.toolCalls} tools · {r.messages} messages · last output <Ago at={r.lastOutputAt} />
            </div>
          </div>
        ))}
        {f.reviews.map((r) => (
          <ReviewRow key={r.id} r={r} />
        ))}
      </Section>
      <Section title="Waiting" count={data.waiting.reviews.length}>
        {data.waiting.reviews.map((r) => (
          <ReviewRow key={r.id} r={r} />
        ))}
      </Section>
      <Section title="Needs attention" count={n.reviews.length + n.feedback.length + n.tickets.length + n.phases.length + n.gates.length}>
        {n.reviews.map((r) => (
          <ReviewRow key={r.id} r={r} />
        ))}
        {n.feedback.map((fb) => (
          <a key={fb.id} href={fb.url || fb.prUrl} target="_blank" rel="noreferrer"
            className="block rounded-md border border-white/5 bg-white/[0.02] px-2 py-1.5 hover:border-white/20">
            <div className="flex items-center justify-between gap-2">
              <span className="truncate font-mono text-[11px] text-white/60">
                {fb.repoName}#{fb.prNumber}
              </span>
              <Badge value={fb.state} />
            </div>
            <div className="truncate text-[12px] text-white/80">{fb.prTitle}</div>
            <div className="text-[11px] text-white/40">
              feedback from {fb.author} · <Ago at={fb.submittedAt} />
            </div>
          </a>
        ))}
      </Section>
    </div>
  );
}
