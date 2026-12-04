import { useState } from "react";
import { NavLink, Outlet } from "react-router-dom";
import { useLiveStatus } from "../live";
import { Tray, useOverview } from "./Tray";

const nav: { to: string; label: string; ready?: boolean }[] = [
  { to: "/command-center", label: "Command center", ready: true },
  { to: "/tickets", label: "Tickets", ready: true },
  { to: "/workflows", label: "Workflows", ready: true },
  { to: "/reports", label: "Status updates", ready: true },
  { to: "/reviews", label: "Code reviews", ready: true },
  { to: "/my-reviews", label: "My reviews" },
  { to: "/my-prs", label: "My PRs" },
  { to: "/sessions", label: "Sessions" },
  { to: "/settings", label: "Settings", ready: true },
];

function Header() {
  const { data } = useOverview();
  const live = useLiveStatus();
  const c = data?.capacity;
  const u = data?.usage;
  return (
    <header className="flex h-10 items-center gap-4 border-b border-white/10 bg-ink/60 px-4 backdrop-blur-md">
      <div className="flex items-center gap-2 text-[12px] text-white/60" title="Dispatched workers running, out of the dispatch limit">
        <span className="label">Dispatch</span>
        <span className="font-mono">{c ? `${c.dispatchRunning}/${c.dispatchConcurrency}` : "–"}</span>
        {c?.dispatchPaused && <span className="text-amber-200">paused</span>}
      </div>
      <div className="flex items-center gap-2 text-[12px] text-white/60" title="Claude Code processes running across the whole server, out of the overall limit">
        <span className="label">Claude</span>
        <span className="font-mono">{c ? `${c.harnessInUse}/${c.harnessMax}` : "–"}</span>
      </div>
      <div className="flex items-center gap-2 text-[12px] text-white/60">
        <span className="label">Reviews</span>
        <span className="font-mono">{c ? `${c.reviewsRunning}/${c.reviewConcurrency}` : "–"}</span>
        {c?.reviewsPaused && <span className="text-amber-200">paused</span>}
      </div>
      {u && (
        <div className="flex items-center gap-2 text-[12px] text-white/60" title={u.reason || "New runs may start."}>
          <span className="label">Plan</span>
          {(u.windows ?? []).length === 0 && <span className="text-white/35">no reading yet</span>}
          {(u.windows ?? []).map((w) => (
            <span key={w.name} className="font-mono">
              {w.name?.replace("_", " ")} {Math.round((w.utilization ?? 0) * 100)}%
            </span>
          ))}
          {!u.open && <span className="text-amber-200">new runs waiting</span>}
          {u.usingOverage && <span className="text-orange-300">overage</span>}
        </div>
      )}
      <div className="ml-auto flex items-center gap-1.5 text-[11px] text-white/45">
        <span className={`h-1.5 w-1.5 rounded-full ${live === "live" ? "bg-accent" : "bg-amber-300"}`} />
        {live === "live" ? "live" : live}
      </div>
    </header>
  );
}

export function Shell() {
  const [collapsed, setCollapsed] = useState(false);
  return (
    <div className="flex h-full">
      <aside className={`flex shrink-0 flex-col border-r border-white/10 bg-ink-2/70 backdrop-blur-md transition-all ${collapsed ? "w-12" : "w-52"}`}>
        <div className="flex h-10 items-center justify-between border-b border-white/10 px-3">
          {!collapsed && <span className="font-mono text-[13px] font-semibold tracking-tight text-accent">daftpunk</span>}
          <button className="text-white/40 hover:text-white" onClick={() => setCollapsed(!collapsed)} aria-label="Toggle sidebar">
            {collapsed ? "»" : "«"}
          </button>
        </div>
        <nav className="flex-1 space-y-0.5 p-2">
          {nav.map((n) => (
            <NavLink
              key={n.to}
              to={n.to}
              title={n.label}
              className={({ isActive }) =>
                `flex items-center gap-2 rounded-md px-2 py-1.5 text-[12.5px] ${
                  isActive ? "bg-accent/10 text-accent" : n.ready ? "text-white/75 hover:bg-white/5" : "text-white/35 hover:bg-white/5"
                }`
              }
            >
              <span className="w-4 text-center">{n.label[0]}</span>
              {!collapsed && <span className="truncate">{n.label}</span>}
            </NavLink>
          ))}
        </nav>
      </aside>
      <div className="flex min-w-0 flex-1 flex-col">
        <Header />
        <div className="flex min-h-0 flex-1">
          <main className="min-w-0 flex-1 overflow-y-auto p-5">
            <Outlet />
          </main>
          <aside className="w-72 shrink-0 overflow-y-auto border-l border-white/10 bg-ink-2/40 p-4 backdrop-blur-md">
            <Tray />
          </aside>
        </div>
      </div>
    </div>
  );
}
