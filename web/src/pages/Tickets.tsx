import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { Link } from "react-router-dom";
import { api, ticketStates, unwrap, type Ticket } from "../api/client";
import { Badge, Hint } from "../components/Badge";
import { Ago } from "../components/Refs";
import { NewTicketForm } from "./NewTicket";

// IssueRef shows owner/repo#number as a link to the issue, or a draft marker for a draft item.
export function IssueRef({ t }: { t: Pick<Ticket, "kind" | "repoOwner" | "repoName" | "issueNumber" | "url"> }) {
  if (t.kind === "local") {
    return <Badge value="not filed yet" meaning="waiting" title="Created in daftpunk. It is filed as an issue when filing is on in settings." />;
  }
  if (t.kind === "draft" || t.issueNumber == null) {
    return <Badge value="draft item" meaning="neutral" title="A draft item on the project. It has no issue yet and is never dispatched." />;
  }
  return (
    <a className="ref" href={t.url} target="_blank" rel="noreferrer">
      {t.repoOwner}/{t.repoName}#{t.issueNumber}
    </a>
  );
}

export function TicketTitle({ t }: { t: Pick<Ticket, "title" | "url" | "kind"> }) {
  if (!t.url) return <span className="text-white/90">{t.title || "Untitled"}</span>;
  return (
    <a className="text-white/90 hover:text-accent" href={t.url} target="_blank" rel="noreferrer">
      {t.title || "Untitled issue"}
    </a>
  );
}

function Pill({ on, onClick, children }: { on: boolean; onClick: () => void; children: React.ReactNode }) {
  return (
    <button
      onClick={onClick}
      className={`rounded-md px-2 py-0.5 text-[12px] ${on ? "bg-accent/15 text-accent" : "text-white/50 hover:bg-white/5"}`}
    >
      {children}
    </button>
  );
}

export function TicketsPage() {
  const [projectId, setProjectId] = useState("");
  const [state, setState] = useState("");
  const [kind, setKind] = useState("");
  const [q, setQ] = useState("");
  const [creating, setCreating] = useState(false);
  const projects = useQuery({ queryKey: ["projects", "list"], queryFn: () => unwrap(api.GET("/projects")) });
  const tickets = useQuery({
    queryKey: ["tickets", "list", projectId, state, kind, q],
    queryFn: () =>
      unwrap(
        api.GET("/tickets", {
          params: {
            query: {
              ...(projectId ? { projectId } : {}),
              ...(state ? { state: state as Ticket["state"] } : {}),
              ...(kind ? { kind: kind as "issue" | "draft" | "local" } : {}),
              ...(q.trim() ? { q: q.trim() } : {}),
            },
          },
        }),
      ),
  });

  const none = projects.data && projects.data.length === 0;
  return (
    <div className="space-y-4">
      <div className="flex items-baseline justify-between">
        <h1 className="text-[16px] font-semibold text-white/90">Tickets</h1>
        <span className="flex items-center gap-2 text-[12px] text-white/40">
          {tickets.data ? `${tickets.data.length} shown` : ""}
          {!creating && projects.data && projects.data.length > 0 && (
            <button className="btn" onClick={() => setCreating(true)}>New ticket</button>
          )}
        </span>
      </div>
      {creating && <NewTicketForm onDone={() => setCreating(false)} />}

      {none && (
        <div className="panel p-4 text-[13px] text-white/60">
          No GitHub Projects are followed yet. Choose them in{" "}
          <Link to="/settings" className="text-accent hover:underline">
            settings
          </Link>
          ; their issues appear here as tickets within a minute.
        </div>
      )}

      {!none && (
        <div className="panel space-y-2 p-3">
          <div className="flex flex-wrap items-center gap-2">
            <select
              value={projectId}
              onChange={(e) => setProjectId(e.target.value)}
              className="rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/80"
              aria-label="Project"
            >
              <option value="">All followed projects</option>
              {projects.data?.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.title} ({p.owner}/{p.number})
                </option>
              ))}
            </select>
            <input
              value={q}
              onChange={(e) => setQ(e.target.value)}
              placeholder="Search title, repository, #number, or label"
              className="min-w-[14rem] flex-1 rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/85 outline-none placeholder:text-white/25 focus:border-accent/50"
            />
            <div className="flex gap-1">
              <Pill on={kind === ""} onClick={() => setKind("")}>
                issues and drafts
              </Pill>
              <Pill on={kind === "issue"} onClick={() => setKind("issue")}>
                issues
              </Pill>
              <Pill on={kind === "draft"} onClick={() => setKind("draft")}>
                draft items
              </Pill>
              <Pill on={kind === "local"} onClick={() => setKind("local")}>
                not filed
              </Pill>
            </div>
          </div>
          <div className="flex flex-wrap gap-1">
            <Pill on={state === ""} onClick={() => setState("")}>
              all states
            </Pill>
            {ticketStates.map((s) => (
              <Pill key={s} on={state === s} onClick={() => setState(s)}>
                {s.replaceAll("_", " ")}
              </Pill>
            ))}
          </div>
        </div>
      )}

      {tickets.error && <p className="text-red-300">{String(tickets.error)}</p>}
      {tickets.isLoading && <p className="text-white/40">Loading…</p>}
      {tickets.data && tickets.data.length === 0 && !none && <p className="text-white/40">No tickets match.</p>}
      {tickets.data && tickets.data.length > 0 && (
        <div className="panel overflow-x-auto">
          <table className="w-full min-w-[52rem] text-left">
            <thead className="border-b border-white/10 text-[11px] uppercase tracking-wider text-white/35">
              <tr>
                <th className="px-3 py-2 font-medium">Ticket</th>
                <th className="px-3 py-2 font-medium">State</th>
                <th className="px-3 py-2 font-medium">Priority</th>
                <th className="px-3 py-2 font-medium">Type</th>
                <th className="px-3 py-2 font-medium">Blocked by</th>
                <th className="px-3 py-2 font-medium">Assignees</th>
                <th className="px-3 py-2 font-medium">Updated on GitHub</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {tickets.data.map((t) => (
                <tr key={t.id} className="hover:bg-white/[0.03]">
                  <td className="max-w-[30rem] px-3 py-2">
                    <div className="truncate">
                      <TicketTitle t={t} />
                    </div>
                    <div className="flex flex-wrap items-center gap-2">
                      <IssueRef t={t} />
                      {t.labels.slice(0, 4).map((l) => (
                        <span key={l} className="rounded bg-white/5 px-1 text-[10.5px] text-white/45">
                          {l}
                        </span>
                      ))}
                      <Link to={`/tickets/${t.id}`} className="text-[11px] text-white/40 hover:text-accent">
                        details
                      </Link>
                    </div>
                  </td>
                  <td className="px-3 py-2">
                    <div className="flex flex-col items-start gap-0.5">
                      <Badge value={t.state} />
                      {t.statusOption && <span className="text-[11px] text-white/40">Status: {t.statusOption}</span>}
                      {t.currentPhase && (
                        <span className="text-[11px] text-white/55">
                          {t.workflowName}: {t.currentPhase} ({t.phaseStatus})
                        </span>
                      )}
                    </div>
                  </td>
                  <td className="px-3 py-2">
                    <Badge value={t.priority} />
                  </td>
                  <td className="px-3 py-2 text-[12px] text-white/60">{t.type}</td>
                  <td className="px-3 py-2 text-[12px]">
                    {t.blockedByOpen > 0 ? (
                      <Hint text="Open issues this one is blocked by on GitHub">
                        <span className="text-amber-200">{t.blockedByOpen} open</span>
                      </Hint>
                    ) : (
                      <span className="text-white/25">none</span>
                    )}
                  </td>
                  <td className="px-3 py-2 text-[12px] text-white/55">{t.assignees.join(", ") || <span className="text-white/25">nobody</span>}</td>
                  <td className="px-3 py-2">
                    <Ago at={t.githubUpdatedAt} />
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
