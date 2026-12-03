import { useQuery } from "@tanstack/react-query";
import { Link, useParams } from "react-router-dom";
import { api, unwrap, type Dependency } from "../api/client";
import { Badge } from "../components/Badge";
import { Ago } from "../components/Refs";
import { IssueRef, TicketTitle } from "./Tickets";
import { Contract, Filing, History, Questions, WorkflowPanel } from "./TicketWorkflow";

function Field({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="space-y-0.5">
      <div className="label">{label}</div>
      <div className="text-[12.5px] text-white/80">{children}</div>
    </div>
  );
}

function DepList({ title, deps, empty }: { title: string; deps: Dependency[]; empty: string }) {
  return (
    <div className="panel space-y-2 p-3">
      <div className="label">{title}</div>
      {deps.length === 0 && <p className="text-[12px] text-white/35">{empty}</p>}
      <ul className="space-y-1">
        {deps.map((d) => (
          <li key={`${d.owner}/${d.repo}#${d.number}`} className="flex flex-wrap items-center gap-2 text-[12.5px]">
            <Badge value={d.state || "unknown"} meaning={d.state === "closed" ? "done" : "waiting"} />
            <a className="ref" href={d.url} target="_blank" rel="noreferrer">
              {d.owner}/{d.repo}#{d.number}
            </a>
            <span className="truncate text-white/70">{d.title}</span>
            {d.ticketId ? (
              <Link to={`/tickets/${d.ticketId}`} className="text-[11px] text-white/40 hover:text-accent">
                ticket
              </Link>
            ) : (
              <span className="text-[11px] text-white/30">not on a followed project</span>
            )}
          </li>
        ))}
      </ul>
    </div>
  );
}

export function TicketDetailPage() {
  const { id = "" } = useParams();
  const { data: t, error, isLoading } = useQuery({
    queryKey: ["tickets", "detail", id],
    queryFn: () => unwrap(api.GET("/tickets/{ticketId}", { params: { path: { ticketId: id } } })),
  });
  if (error) return <p className="text-red-300">{String(error.message)}</p>;
  if (isLoading || !t) return <p className="text-white/40">Loading…</p>;

  const fields = Object.entries(t.fields).filter(([k]) => !["Status", "Priority"].includes(k));
  return (
    <div className="space-y-4">
      <div className="space-y-1">
        <Link to="/tickets" className="text-[12px] text-white/40 hover:text-accent">
          ← Tickets
        </Link>
        <h1 className="text-[16px] font-semibold">
          <TicketTitle t={t} />
        </h1>
        <div className="flex flex-wrap items-center gap-2">
          <IssueRef t={t} />
          <Badge value={t.state} />
          <Badge value={t.priority} />
          {t.issueState === "closed" && <Badge value={t.stateReason ? `closed: ${t.stateReason.toLowerCase().replaceAll("_", " ")}` : "closed"} meaning="done" />}
          {t.removed && <Badge value="no longer on the project" meaning="attention" />}
          {t.archived && <Badge value="archived on the project" meaning="neutral" />}
        </div>
      </div>

      <div className="panel grid grid-cols-2 gap-3 p-3 sm:grid-cols-4">
        <Field label="Project">{t.projectTitle}</Field>
        <Field label="Status on GitHub">{t.statusOption || <span className="text-white/35">not set</span>}</Field>
        <Field label="Type">{t.type}</Field>
        <Field label="Assignees">{t.assignees.join(", ") || <span className="text-white/35">nobody</span>}</Field>
        <Field label="Labels">{t.labels.join(", ") || <span className="text-white/35">none</span>}</Field>
        <Field label="Parent issue">{t.parentRef || <span className="text-white/35">none</span>}</Field>
        <Field label="Updated on GitHub">
          <Ago at={t.githubUpdatedAt} />
        </Field>
        <Field label="Copied here">
          <Ago at={t.updatedAt} />
        </Field>
        {fields.map(([k, v]) => (
          <Field key={k} label={k}>
            {v}
          </Field>
        ))}
      </div>

      <Filing t={t} />
      <WorkflowPanel t={t} />
      <Questions t={t} />

      <div className="grid gap-3 md:grid-cols-2">
        <DepList title="Blocked by" deps={t.blockedBy} empty="Not blocked by any issue on GitHub." />
        <DepList title="Blocks" deps={t.blocks} empty="Blocks no ticket here." />
      </div>

      <div className="panel space-y-2 p-3">
        <div className="label">Body, as written on GitHub</div>
        {/* Issue text is untrusted: it is shown as plain text, never rendered as HTML. */}
        {t.body ? (
          <pre className="max-h-[32rem] overflow-auto whitespace-pre-wrap break-words font-mono text-[12px] leading-relaxed text-white/75">
            {t.body}
          </pre>
        ) : (
          <p className="text-[12px] text-white/35">No body.</p>
        )}
      </div>

      {t.kind !== "draft" && <Contract t={t} />}
      <History id={t.id} updatedAt={t.updatedAt} />
    </div>
  );
}
