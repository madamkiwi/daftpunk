import { useQueryClient } from "@tanstack/react-query";
import { createContext, useContext, useEffect, useState, type ReactNode } from "react";

// One shared connection to the server's event stream. Events name topics only; each topic marks
// the queries that show its data as stale, and React Query refetches the ones on screen. No page
// opens its own connection or polls. Forms keep their own local state, so a refetch never
// discards text the operator is typing.
const topicQueries: Record<string, string[]> = {
  reviews: ["reviews", "overview"],
  runs: ["runs", "overview", "reviews", "planner"],
  feedback: ["feedback", "overview"],
  sessions: ["sessions"],
  settings: ["settings", "overview", "projects", "sync"],
  planner: ["planner", "tickets"],
  tickets: ["tickets", "projects", "sync", "workflows", "overview", "work-streams"],
};

type Status = "connecting" | "live" | "reconnecting";
const LiveContext = createContext<Status>("connecting");
export const useLiveStatus = () => useContext(LiveContext);

export function LiveProvider({ children }: { children: ReactNode }) {
  const qc = useQueryClient();
  const [status, setStatus] = useState<Status>("connecting");
  useEffect(() => {
    const es = new EventSource("/api/v1/events");
    let wasLive = false;
    es.onopen = () => {
      setStatus("live");
      // There is no replay: after a reconnect, refetch everything that is shown.
      if (wasLive) qc.invalidateQueries();
      wasLive = true;
    };
    es.onerror = () => setStatus("reconnecting");
    es.addEventListener("topics", (e) => {
      const keys = new Set<string>();
      for (const t of (e as MessageEvent<string>).data.split(",")) for (const k of topicQueries[t] ?? []) keys.add(k);
      for (const k of keys) qc.invalidateQueries({ queryKey: [k] });
    });
    return () => es.close();
  }, [qc]);
  return <LiveContext.Provider value={status}>{children}</LiveContext.Provider>;
}
