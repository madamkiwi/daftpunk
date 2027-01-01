import * as Tooltip from "@radix-ui/react-tooltip";

// One badge pattern, one colour per meaning, used for every status on every page.
// "progress" is a ticket's position on the board. It is not live work, so it has no pulse.
type Meaning = "active" | "progress" | "waiting" | "done" | "failed" | "attention" | "neutral";

const colours: Record<Meaning, string> = {
  active: "border-accent/50 bg-accent/10 text-accent",
  progress: "border-sky-300/40 bg-sky-300/10 text-sky-200",
  waiting: "border-amber-300/40 bg-amber-300/10 text-amber-200",
  done: "border-emerald-300/30 bg-emerald-300/5 text-emerald-200/80",
  failed: "border-red-400/50 bg-red-400/10 text-red-300",
  attention: "border-orange-400/50 bg-orange-400/10 text-orange-300",
  neutral: "border-white/15 bg-white/5 text-white/55",
};

const meaningOf: Record<string, Meaning> = {
  running: "active",
  posting: "active",
  queued: "waiting",
  waiting_draft: "waiting",
  waiting_plan_limit: "waiting",
  succeeded: "done",
  published: "done",
  APPROVE: "done",
  APPROVED: "done",
  failed: "failed",
  rejected: "failed",
  REQUEST_CHANGES: "failed",
  CHANGES_REQUESTED: "failed",
  needs_attention: "attention",
  unknown: "attention",
  draft: "neutral",
  skipped: "neutral",
  planning: "progress",
  awaiting_input: "attention",
  executing: "progress",
  awaiting_validation: "progress",
  validated: "done",
  closed: "done",
  ready: "waiting",
  blocked: "attention",
  pending: "neutral",
  cancelled: "neutral",
  attached: "neutral",
  in_progress: "progress",
  finished: "done",
  P0: "failed",
  P1: "attention",
  P2: "waiting",
  P3: "neutral",
};

const labels: Record<string, string> = {
  waiting_draft: "waiting for draft",
  waiting_plan_limit: "waiting for plan limit",
  needs_attention: "needs attention",
  REQUEST_CHANGES: "request changes",
  APPROVE: "approve",
  CHANGES_REQUESTED: "changes requested",
  COMMENTED: "commented",
  APPROVED: "approved",
};

export function Badge({ value, meaning, title }: { value: string; meaning?: Meaning; title?: string }) {
  if (!value) return null;
  const m = meaning ?? meaningOf[value] ?? "neutral";
  const badge = (
    <span className={`inline-flex items-center gap-1 whitespace-nowrap rounded border px-1.5 py-px text-[11px] font-medium ${colours[m]}`}>
      {m === "active" && <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-accent" />}
      {labels[value] ?? value.replaceAll("_", " ")}
    </span>
  );
  return title ? <Hint text={title}>{badge}</Hint> : badge;
}

// Hint is the shared tooltip, built on the Radix primitive.
export function Hint({ text, children }: { text: string; children: React.ReactNode }) {
  return (
    <Tooltip.Root delayDuration={250}>
      <Tooltip.Trigger asChild>{children}</Tooltip.Trigger>
      <Tooltip.Portal>
        <Tooltip.Content
          sideOffset={4}
          className="z-50 max-w-xs rounded-md border border-white/15 bg-ink-2/95 px-2 py-1 text-[11.5px] text-white/80 shadow-lg backdrop-blur-md"
        >
          {text}
        </Tooltip.Content>
      </Tooltip.Portal>
    </Tooltip.Root>
  );
}
