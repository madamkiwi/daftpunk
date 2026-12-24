import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { api, ticketStates, unwrap, type Project, type ProjectRef } from "../api/client";
import { Badge, Hint } from "../components/Badge";
import { Ago } from "../components/Refs";

const sameRef = (a: ProjectRef, b: ProjectRef) => a.owner.toLowerCase() === b.owner.toLowerCase() && a.number === b.number;

// useFollowed reads and changes github.projects in settings. Following a project only changes
// daftpunk's own settings; nothing is written to GitHub.
function useFollowed() {
  const qc = useQueryClient();
  const settings = useQuery({ queryKey: ["settings"], queryFn: () => unwrap(api.GET("/settings")) });
  const followed: ProjectRef[] = settings.data?.settings?.github?.projects ?? [];
  const save = useMutation({
    mutationFn: (projects: ProjectRef[]) => unwrap(api.PATCH("/settings", { body: { github: { projects } } })),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["settings"] });
      qc.invalidateQueries({ queryKey: ["projects"] });
      qc.invalidateQueries({ queryKey: ["sync"] });
    },
  });
  return {
    followed,
    loading: settings.isLoading,
    error: save.error,
    follow: (r: ProjectRef) => save.mutate([...followed.filter((f) => !sameRef(f, r)), r]),
    unfollow: (r: ProjectRef) => save.mutate(followed.filter((f) => !sameRef(f, r))),
    pending: save.isPending,
  };
}

function Available({ f }: { f: ReturnType<typeof useFollowed> }) {
  const [open, setOpen] = useState(false);
  const [owner, setOwner] = useState("");
  const [number, setNumber] = useState("");
  const list = useQuery({
    queryKey: ["github", "available"],
    queryFn: () => unwrap(api.GET("/github/projects")),
    enabled: open,
    staleTime: 60_000,
  });
  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center gap-2">
        <button className="btn" onClick={() => setOpen(!open)}>
          {open ? "Hide projects you can follow" : "Show projects you can follow"}
        </button>
        <form
          className="flex items-center gap-1"
          onSubmit={(e) => {
            e.preventDefault();
            const n = Number(number);
            if (owner.trim() && n > 0) {
              f.follow({ owner: owner.trim(), number: n });
              setOwner("");
              setNumber("");
            }
          }}
        >
          <input
            value={owner}
            onChange={(e) => setOwner(e.target.value)}
            placeholder="owner"
            aria-label="Project owner"
            className="w-32 rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/85 outline-none focus:border-accent/50"
          />
          <input
            value={number}
            onChange={(e) => setNumber(e.target.value.replace(/\D/g, ""))}
            placeholder="number"
            aria-label="Project number"
            className="w-20 rounded-md border border-white/10 bg-black/30 px-2 py-1 text-[12px] text-white/85 outline-none focus:border-accent/50"
          />
          <button className="btn" disabled={!owner.trim() || !number || f.pending}>
            Follow
          </button>
        </form>
      </div>
      {open && list.isLoading && <p className="text-[12px] text-white/40">Asking GitHub…</p>}
      {open && list.error && <p className="text-[12px] text-red-300">{String(list.error.message)}</p>}
      {open && list.data && (
        <ul className="divide-y divide-white/5 rounded-md border border-white/10">
          {list.data.length === 0 && <li className="px-3 py-2 text-[12px] text-white/40">gh can see no projects.</li>}
          {list.data.map((p) => {
            const on = f.followed.some((r) => sameRef(r, p));
            return (
              <li key={`${p.owner}/${p.number}`} className="flex flex-wrap items-center gap-2 px-3 py-1.5 text-[12.5px]">
                <a className="text-white/85 hover:text-accent" href={p.url} target="_blank" rel="noreferrer">
                  {p.title}
                </a>
                <span className="font-mono text-[11px] text-white/40">
                  {p.owner}/{p.number}
                </span>
                {p.closed && <Badge value="closed" meaning="neutral" />}
                <button
                  className={`btn ml-auto ${on ? "" : "btn-accent"}`}
                  disabled={f.pending}
                  onClick={() => (on ? f.unfollow(p) : f.follow({ owner: p.owner, number: p.number }))}
                >
                  {on ? "Unfollow" : "Follow"}
                </button>
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}

// Mapping lets the operator correct which ticket state each Status option means. It keeps its own
// draft until saved, so a live refresh never discards an edit in progress.
function Mapping({ p }: { p: Project }) {
  const qc = useQueryClient();
  const [draft, setDraft] = useState<Record<string, string> | null>(null);
  const current = draft ?? p.stateMap;
  const save = useMutation({
    mutationFn: (stateMap: Record<string, string>) =>
      unwrap(
        api.PATCH("/projects/{projectId}", {
          params: { path: { projectId: p.id } },
          body: { stateMap: stateMap as Record<string, Project["statusOptions"][number]["state"]> },
        }),
      ),
    onSuccess: () => {
      setDraft(null);
      qc.invalidateQueries({ queryKey: ["projects"] });
      qc.invalidateQueries({ queryKey: ["tickets"] });
    },
  });
  const primary = useMutation({
    mutationFn: (primaryRepo: string) =>
      unwrap(api.PATCH("/projects/{projectId}", { params: { path: { projectId: p.id } }, body: { primaryRepo } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["projects"] }),
  });

  if (p.statusOptions.length === 0) {
    return <p className="text-[12px] text-white/40">This project has no Status field, so every open issue is a draft ticket.</p>;
  }
  return (
    <div className="space-y-3">
      <div className="space-y-1">
        <div className="label">Status option → ticket state</div>
        <table className="text-[12.5px]">
          <tbody>
            {p.statusOptions.map((o) => {
              return (
                <tr key={o.name}>
                  <td className="py-0.5 pr-3 text-white/80">{o.name}</td>
                  <td className="py-0.5 pr-2">
                    <select
                      value={current[o.name] ?? ""}
                      onChange={(e) => {
                        const next = { ...current };
                        if (e.target.value) next[o.name] = e.target.value;
                        else delete next[o.name];
                        setDraft(next);
                      }}
                      aria-label={`State for ${o.name}`}
                      className="rounded-md border border-white/10 bg-black/30 px-1.5 py-0.5 text-[12px] text-white/80"
                    >
                      <option value="">{o.corrected ? "automatic, by name" : `automatic (${o.state.replaceAll("_", " ")})`}</option>
                      {ticketStates.map((s) => (
                        <option key={s} value={s}>
                          {s.replaceAll("_", " ")}
                        </option>
                      ))}
                    </select>
                  </td>
                  <td className="py-0.5">
                    {!o.recognised && !o.corrected && (
                      <Hint text="This name matched no known meaning, so it falls back to draft. Choose a state if that is wrong.">
                        <span className="text-[11px] text-amber-200">not recognised</span>
                      </Hint>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
        <p className="text-[11px] text-white/35">A closed issue is always closed, whatever its Status.</p>
        {draft && (
          <div className="flex gap-1.5">
            <button className="btn btn-accent" disabled={save.isPending} onClick={() => save.mutate(draft)}>
              Save mapping
            </button>
            <button className="btn" onClick={() => setDraft(null)}>
              Discard
            </button>
          </div>
        )}
        {save.error && <p className="text-[12px] text-red-300">{String(save.error.message)}</p>}
      </div>

      {p.repos.length > 0 && (
        <div className="space-y-1">
          <div className="label">Primary repository</div>
          <select
            value={p.repos.find((r) => r.primary) ? `${p.repos.find((r) => r.primary)!.owner}/${p.repos.find((r) => r.primary)!.name}` : ""}
            onChange={(e) => primary.mutate(e.target.value)}
            aria-label="Primary repository"
            className="rounded-md border border-white/10 bg-black/30 px-1.5 py-0.5 text-[12px] text-white/80"
          >
            {p.repos.map((r) => (
              <option key={`${r.owner}/${r.name}`} value={`${r.owner}/${r.name}`}>
                {r.owner}/{r.name} ({r.issueCount} {r.issueCount === 1 ? "issue" : "issues"})
              </option>
            ))}
          </select>
          {primary.error && <p className="text-[12px] text-red-300">{String(primary.error.message)}</p>}
        </div>
      )}
    </div>
  );
}

// DispatchSwitch turns the dispatcher on or off for one project. Every project starts with it off.
function DispatchSwitch({ p }: { p: Project }) {
  const qc = useQueryClient();
  const toggle = useMutation({
    mutationFn: () =>
      unwrap(api.PATCH("/projects/{projectId}", { params: { path: { projectId: p.id } }, body: { dispatchEnabled: !p.dispatchEnabled } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["projects"] }),
  });
  return (
    <Hint text={p.dispatchEnabled ? "Workers run on started tickets in this project, in dry-run mode." : "No worker runs on this project until you turn dispatch on."}>
      <button className={`btn ${p.dispatchEnabled ? "btn-accent" : ""}`} disabled={toggle.isPending} onClick={() => toggle.mutate()}>
        {p.dispatchEnabled ? "Dispatch on" : "Dispatch off"}
      </button>
    </Hint>
  );
}

type LabelRule = Project["labelRules"][number];

// LabelRules edits a project's label rules: an open to-do issue that carries a rule's label, and
// never had a workflow, gets that workflow attached and started while the project's dispatch is
// on. This is how an issue filed by a monitoring job is picked up without the operator.
function LabelRules({ p }: { p: Project }) {
  const qc = useQueryClient();
  const [draft, setDraft] = useState<LabelRule[] | null>(null);
  const [label, setLabel] = useState("");
  const [workflowId, setWorkflowId] = useState("");
  const workflows = useQuery({ queryKey: ["workflows", "list"], queryFn: () => unwrap(api.GET("/workflows")) });
  const save = useMutation({
    mutationFn: (labelRules: LabelRule[]) =>
      unwrap(api.PATCH("/projects/{projectId}", { params: { path: { projectId: p.id } }, body: { labelRules } })),
    onSuccess: () => {
      setDraft(null);
      qc.invalidateQueries({ queryKey: ["projects"] });
    },
  });
  const rules = draft ?? p.labelRules;
  const nameOf = (id: string) => workflows.data?.find((w) => w.id === id)?.name ?? "unknown workflow";
  const add = () => {
    if (!label.trim() || !workflowId) return;
    setDraft([...rules, { label: label.trim(), workflowId }]);
    setLabel("");
  };
  return (
    <div className="space-y-1">
      <div className="flex items-center gap-2">
        <div className="label">Label rules</div>
        {rules.length > 0 && !p.dispatchEnabled && <span className="text-[11px] text-amber-200/80">wait until dispatch is on</span>}
      </div>
      {rules.length === 0 && <p className="text-[12px] text-white/40">No label starts work on its own.</p>}
      {rules.length > 0 && (
        <ul className="space-y-0.5 text-[12.5px]">
          {rules.map((r, i) => (
            <li key={r.label} className="flex items-center gap-2">
              <span className="font-mono text-white/85">{r.label}</span>
              <span className="text-white/40">starts</span>
              <span className="text-white/80">{nameOf(r.workflowId)}</span>
              {i === 0 && rules.length > 1 && <span className="text-[11px] text-white/35">checked first</span>}
              <button className="btn ml-auto" onClick={() => setDraft(rules.filter((_, j) => j !== i))}>
                Remove
              </button>
            </li>
          ))}
        </ul>
      )}
      <div className="flex flex-wrap items-center gap-1.5">
        <input
          value={label}
          onChange={(e) => setLabel(e.target.value)}
          onKeyDown={(e) => e.key === "Enter" && add()}
          placeholder="label, for example implement"
          aria-label="Label"
          className="rounded-md border border-white/10 bg-black/30 px-1.5 py-0.5 text-[12px] text-white/80"
        />
        <select
          value={workflowId}
          onChange={(e) => setWorkflowId(e.target.value)}
          aria-label="Workflow for the label"
          className="rounded-md border border-white/10 bg-black/30 px-1.5 py-0.5 text-[12px] text-white/80"
        >
          <option value="">choose a workflow</option>
          {(workflows.data ?? []).map((w) => (
            <option key={w.id} value={w.id}>
              {w.name}
            </option>
          ))}
        </select>
        <button className="btn" disabled={!label.trim() || !workflowId} onClick={add}>
          Add rule
        </button>
      </div>
      <p className="text-[11px] text-white/35">
        An open issue in a to-do Status, with no workflow yet, that carries the label gets the workflow attached and started. Anyone who can label issues in the repository can start work this way.
      </p>
      {draft && (
        <div className="flex gap-1.5">
          <button className="btn btn-accent" disabled={save.isPending} onClick={() => save.mutate(draft)}>
            Save rules
          </button>
          <button className="btn" onClick={() => setDraft(null)}>
            Discard
          </button>
        </div>
      )}
      {save.error && <p className="text-[12px] text-red-300">{String(save.error.message)}</p>}
    </div>
  );
}

function ProjectCard({ p, f, error }: { p: Project; f: ReturnType<typeof useFollowed>; error?: string }) {
  const [showMap, setShowMap] = useState(false);
  const open = Object.entries(p.counts)
    .filter(([k]) => k !== "closed" && k !== "removed" && k !== "drafts")
    .reduce((n, [, v]) => n + v, 0);
  const unrecognised = p.statusOptions.filter((o) => !o.recognised && !o.corrected).length;
  return (
    <li className="space-y-2 px-3 py-2.5">
      <div className="flex flex-wrap items-center gap-2">
        <a className="text-[13px] font-medium text-white/90 hover:text-accent" href={p.url} target="_blank" rel="noreferrer">
          {p.title}
        </a>
        <span className="font-mono text-[11px] text-white/40">
          {p.owner}/{p.number}
        </span>
        {p.closed && <Badge value="closed on GitHub" meaning="neutral" />}
        <DispatchSwitch p={p} />
        {unrecognised > 0 && <Badge value={`${unrecognised} status ${unrecognised === 1 ? "option" : "options"} not recognised`} meaning="attention" />}
        <button className="btn ml-auto" onClick={() => setShowMap(!showMap)}>
          {showMap ? "Hide mapping" : "State mapping"}
        </button>
        <button className="btn" disabled={f.pending} onClick={() => f.unfollow(p)}>
          Unfollow
        </button>
      </div>
      <div className="flex flex-wrap gap-x-4 gap-y-1 text-[12px] text-white/50">
        <span>{open} open</span>
        <span>{p.counts.closed ?? 0} closed</span>
        <span>{p.counts.drafts ?? 0} draft items</span>
        {(p.counts.removed ?? 0) > 0 && <span>{p.counts.removed} removed from the project</span>}
        <span>
          synced <Ago at={p.lastSyncedAt} />
        </span>
      </div>
      {(error || p.syncError) && <p className="text-[12px] text-red-300">Last read failed: {error || p.syncError}</p>}
      <LabelRules p={p} />
      {showMap && <Mapping p={p} />}
    </li>
  );
}

// FileIssuesSwitch turns on filing tickets created in daftpunk as issues. Off by default.
function FileIssuesSwitch() {
  const qc = useQueryClient();
  const settings = useQuery({ queryKey: ["settings"], queryFn: () => unwrap(api.GET("/settings")) });
  const on = !!settings.data?.settings?.github?.fileIssues;
  const save = useMutation({
    mutationFn: (fileIssues: boolean) => unwrap(api.PATCH("/settings", { body: { github: { fileIssues } } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["settings"] }),
  });
  return (
    <label className="flex items-center gap-1.5 text-[12px] text-white/75"
      title="File tickets created in daftpunk as issues in their repository and add them to the project, under your GitHub name.">
      <input type="checkbox" checked={on} onChange={(e) => save.mutate(e.target.checked)} className="accent-[#3ef08f]" />
      File new tickets as issues
      {on && <span className="text-[11px] text-amber-200/80">writes to GitHub under your name</span>}
    </label>
  );
}

// CloseIssuesSwitch turns on closing the issue of a workflow that finished without a pull request.
function CloseIssuesSwitch() {
  const qc = useQueryClient();
  const settings = useQuery({ queryKey: ["settings"], queryFn: () => unwrap(api.GET("/settings")) });
  const on = !!settings.data?.settings?.github?.closeIssues;
  const save = useMutation({
    mutationFn: (closeIssues: boolean) => unwrap(api.PATCH("/settings", { body: { github: { closeIssues } } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["settings"] }),
  });
  return (
    <label className="flex items-center gap-1.5 text-[12px] text-white/75"
      title="When a workflow finishes without a pull request, comment on its issue with what the last command printed, and close it, under your GitHub name.">
      <input type="checkbox" checked={on} onChange={(e) => save.mutate(e.target.checked)} className="accent-[#3ef08f]" />
      Close issues when a workflow finishes
      {on && <span className="text-[11px] text-amber-200/80">writes to GitHub under your name</span>}
    </label>
  );
}

// CommentStatusSwitch turns on comments on the issue when a workflow starts, needs you, or fails,
// and sets the login those comments mention.
function CommentStatusSwitch() {
  const qc = useQueryClient();
  const settings = useQuery({ queryKey: ["settings"], queryFn: () => unwrap(api.GET("/settings")) });
  const on = !!settings.data?.settings?.github?.commentStatus;
  const saved = settings.data?.settings?.github?.mention ?? "";
  const [mention, setMention] = useState<string | null>(null);
  const save = useMutation({
    mutationFn: (github: { commentStatus?: boolean; mention?: string }) => unwrap(api.PATCH("/settings", { body: { github } })),
    onSuccess: () => {
      setMention(null);
      qc.invalidateQueries({ queryKey: ["settings"] });
    },
  });
  return (
    <span className="flex flex-wrap items-center gap-1.5 text-[12px] text-white/75">
      <label className="flex items-center gap-1.5"
        title="Comment on a ticket's issue when its workflow starts, waits for approval, asks a question, or fails, under your GitHub name. Failure comments never carry the command's output.">
        <input type="checkbox" checked={on} onChange={(e) => save.mutate({ commentStatus: e.target.checked })} className="accent-[#3ef08f]" />
        Comment on issues
        {on && <span className="text-[11px] text-amber-200/80">writes to GitHub under your name</span>}
      </label>
      <input className="w-32 rounded-md border border-white/10 bg-black/30 px-2 py-0.5 text-[12px] text-white/85 outline-none placeholder:text-white/25 focus:border-accent/50" placeholder="mention login" aria-label="GitHub login to mention" value={mention ?? saved}
        onChange={(e) => setMention(e.target.value)}
        onBlur={() => mention !== null && mention !== saved && save.mutate({ mention })} />
      {save.isError && <span className="text-[11px] text-red-300/80">{String((save.error as Error).message)}</span>}
    </span>
  );
}

// StatusLabelSwitch turns on the daftpunk: label that shows a ticket's current step on its issue.
function StatusLabelSwitch() {
  const qc = useQueryClient();
  const settings = useQuery({ queryKey: ["settings"], queryFn: () => unwrap(api.GET("/settings")) });
  const on = !!settings.data?.settings?.github?.statusLabel;
  const save = useMutation({
    mutationFn: (statusLabel: boolean) => unwrap(api.PATCH("/settings", { body: { github: { statusLabel } } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["settings"] }),
  });
  return (
    <label className="flex items-center gap-1.5 text-[12px] text-white/75"
      title="Keep one daftpunk: label on a ticket's issue that shows whether it is waiting, running, needs approval, has a question, or failed. Labels stop changing while daftpunk is not running.">
      <input type="checkbox" checked={on} onChange={(e) => save.mutate(e.target.checked)} className="accent-[#3ef08f]" />
      Label issues with their step
      {on && <span className="text-[11px] text-amber-200/80">writes to GitHub under your name</span>}
    </label>
  );
}

// PostUpdatesSwitch lets the operator post project status updates. Off by default.
function PostUpdatesSwitch() {
  const qc = useQueryClient();
  const settings = useQuery({ queryKey: ["settings"], queryFn: () => unwrap(api.GET("/settings")) });
  const on = !!settings.data?.settings?.reports?.postStatusUpdates;
  const save = useMutation({
    mutationFn: (postStatusUpdates: boolean) => unwrap(api.PATCH("/settings", { body: { reports: { postStatusUpdates } } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["settings"] }),
  });
  return (
    <label className="flex items-center gap-1.5 text-[12px] text-white/75" title="Let you post status updates to a GitHub Project, under your name, from the Status updates page.">
      <input type="checkbox" checked={on} onChange={(e) => save.mutate(e.target.checked)} className="accent-[#3ef08f]" />
      Allow posting status updates
    </label>
  );
}

function GitHubProjects() {
  const qc = useQueryClient();
  const f = useFollowed();
  const projects = useQuery({ queryKey: ["projects", "list"], queryFn: () => unwrap(api.GET("/projects")) });
  const status = useQuery({ queryKey: ["sync", "status"], queryFn: () => unwrap(api.GET("/github/sync")) });
  const run = useMutation({
    mutationFn: () => unwrap(api.POST("/github/sync")),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["sync"] });
      qc.invalidateQueries({ queryKey: ["projects"] });
    },
  });
  const errorFor = (owner: string, number: number) =>
    status.data?.find((s) => sameRef(s, { owner, number }))?.error || undefined;
  // A followed project that has never been read has no project row yet; show its status alone.
  const unread = f.followed.filter((r) => !projects.data?.some((p) => sameRef(p, r)));

  return (
    <section className="panel space-y-3 p-3">
      <div className="flex flex-wrap items-baseline gap-2">
        <h2 className="text-[14px] font-semibold text-white/90">GitHub Projects</h2>
        <span className="text-[12px] text-white/40">
          Followed projects are read every minute. Their issues become tickets. Nothing is written to GitHub unless you turn on a switch here.
        </span>
        <FileIssuesSwitch />
        <CloseIssuesSwitch />
        <CommentStatusSwitch />
        <StatusLabelSwitch />
        <PostUpdatesSwitch />
        <button className="btn ml-auto" disabled={run.isPending || f.followed.length === 0} onClick={() => run.mutate()}>
          {run.isPending ? "Reading…" : "Sync now"}
        </button>
      </div>
      {run.error && <p className="text-[12px] text-red-300">{String(run.error.message)}</p>}
      {f.error && <p className="text-[12px] text-red-300">{String(f.error.message)}</p>}

      {(projects.data?.length ?? 0) + unread.length === 0 && !f.loading && (
        <p className="text-[12px] text-white/45">No projects followed yet.</p>
      )}
      <ul className="divide-y divide-white/5 rounded-md border border-white/10 empty:hidden">
        {projects.data?.map((p) => <ProjectCard key={p.id} p={p} f={f} error={errorFor(p.owner, p.number)} />)}
        {unread.map((r) => {
          const err = errorFor(r.owner, r.number);
          return (
            <li key={`${r.owner}/${r.number}`} className="flex flex-wrap items-center gap-2 px-3 py-2.5 text-[12.5px]">
              <span className="font-mono text-white/70">
                {r.owner}/{r.number}
              </span>
              {err ? <span className="text-red-300">Could not read it: {err}</span> : <span className="text-white/40">Waiting for the first read…</span>}
              <button className="btn ml-auto" disabled={f.pending} onClick={() => f.unfollow(r)}>
                Unfollow
              </button>
            </li>
          );
        })}
      </ul>
      <Available f={f} />
    </section>
  );
}

// Dispatch shows the dispatcher's state and its global switches.
function Dispatch() {
  const qc = useQueryClient();
  const settings = useQuery({ queryKey: ["settings"], queryFn: () => unwrap(api.GET("/settings")) });
  const status = useQuery({ queryKey: ["tickets", "dispatch"], queryFn: () => unwrap(api.GET("/dispatch")) });
  const d = settings.data?.settings?.dispatch;
  const save = useMutation({
    mutationFn: (dispatch: Record<string, unknown>) => unwrap(api.PATCH("/settings", { body: { dispatch } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["settings"] }),
  });
  const run = useMutation({
    mutationFn: () => unwrap(api.POST("/dispatch/run")),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["tickets"] }),
  });
  const last = status.data?.last;
  return (
    <section className="panel space-y-3 p-3">
      <div className="flex flex-wrap items-baseline gap-2">
        <h2 className="text-[14px] font-semibold text-white/90">Dispatch</h2>
        <span className="text-[12px] text-white/40">
          Workers run on ready phases of started tickets in projects with dispatch on. Workers never push: they commit on the ticket branch, and daftpunk publishes and merges only when you turn those on below.
        </span>
      </div>
      {d && (
        <div className="flex flex-wrap items-center gap-3 text-[12.5px] text-white/75">
          <label className="flex items-center gap-1.5">
            <input type="checkbox" checked={!!d.paused} onChange={(e) => save.mutate({ paused: e.target.checked })} className="accent-[#3ef08f]" />
            Paused
          </label>
          <label className="flex items-center gap-1.5">
            Workers at once
            <select value={d.concurrency} onChange={(e) => save.mutate({ concurrency: Number(e.target.value) })}
              className="rounded-md border border-white/10 bg-black/30 px-1.5 py-0.5 text-[12px] text-white/80">
              {[1, 2, 3, 4, 6, 8].map((n) => <option key={n} value={n}>{n}</option>)}
            </select>
          </label>
          <label className="flex items-center gap-1.5" title="Push the ticket branch and open its pull request, under your GitHub name, when a worker submits.">
            <input type="checkbox" checked={!!d.publish} onChange={(e) => save.mutate({ publish: e.target.checked })} className="accent-[#3ef08f]" />
            Publish (push and open pull requests)
          </label>
          <label className="flex items-center gap-1.5" title="Update a validated ticket's pull request with its base and squash-merge it, pinned to the checked head, under your GitHub name.">
            <input type="checkbox" checked={!!d.merge} onChange={(e) => save.mutate({ merge: e.target.checked })} className="accent-[#3ef08f]" />
            Merge
          </label>
          <label className="flex items-center gap-1.5" title="When a pull request has unresolved review threads from the authors listed in dispatch.reviewCommentAuthors (greptile-apps[bot] by default), send the ticket back to its worker once per head commit. The worker marks each comment fixed or invalid, and a marked comment is not sent again. Once every comment is marked, a failing check from dispatch.reviewBotChecks (Greptile Review by default) no longer sends the ticket back. Daftpunk never replies to or resolves threads.">
            <input type="checkbox" checked={!!d.addressReviewComments} onChange={(e) => save.mutate({ addressReviewComments: e.target.checked })} className="accent-[#3ef08f]" />
            Address review comments
          </label>
          {(d.publish || d.merge) && <span className="text-[11px] text-amber-200/80">Writes to GitHub under your name.</span>}
          <span className="text-white/40">A worker that stops {d.maxExits} times without submitting asks you what to do.</span>
          <button className="btn ml-auto" disabled={run.isPending} onClick={() => run.mutate()}>
            {run.isPending ? "Checking…" : "Dispatch now"}
          </button>
        </div>
      )}
      {save.error && <p className="text-[12px] text-red-300">{String(save.error.message)}</p>}
      {last?.at && (
        <p className="text-[12px] text-white/45">
          Last pass <Ago at={last.at} />: {last.ready} ready, {last.started} started
          {last.skipped ? ` (${last.skipped})` : ""}{last.phasesMoved ? `, ${last.phasesMoved} gates or merges moved` : ""}{last.ruleStarted ? `, ${last.ruleStarted} started by label rules` : ""}
          {last.worktreesRemoved ? `, ${last.worktreesRemoved} worktrees removed` : ""}
          {last.error && <span className="text-red-300"> · {last.error}</span>}
        </p>
      )}
      {(status.data?.running.length ?? 0) > 0 && (
        <ul className="space-y-1 text-[12px] text-white/70">
          {status.data?.running.map((r) => (
            <li key={r.attemptId} className="flex items-center gap-2">
              <Badge value="running" />
              <a href={`#/tickets/${r.ticketId}`} className="hover:text-accent">{r.phase}</a>
              <span className="text-white/40">{r.taskType}</span>
              <Ago at={r.startedAt} />
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

export function SettingsPage() {
  return (
    <div className="space-y-4">
      <div className="flex items-baseline justify-between">
        <h1 className="text-[16px] font-semibold text-white/90">Settings</h1>
        <span className="text-[12px] text-white/40">Other sections arrive with the stages that use them.</span>
      </div>
      <GitHubProjects />
      <Dispatch />
    </div>
  );
}
