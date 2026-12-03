import createClient from "openapi-fetch";
import type { components, paths } from "./schema";

// Every call goes to the daftpunk server that served this page.
export const api = createClient<paths>({ baseUrl: "/api/v1" });

export type Review = components["schemas"]["Review"];
export type Finding = components["schemas"]["Finding"];
export type Overview = components["schemas"]["Overview"];
export type OverviewReview = components["schemas"]["OverviewReview"];
export type Run = components["schemas"]["Run"];
export type Project = components["schemas"]["Project"];
export type Ticket = components["schemas"]["Ticket"];
export type TicketDetail = components["schemas"]["TicketDetail"];
export type TicketState = components["schemas"]["TicketState"];
export type Dependency = components["schemas"]["Dependency"];
export type ProjectRef = components["schemas"]["ProjectRef"];
export type Workflow = components["schemas"]["Workflow"];
export type Phase = components["schemas"]["Phase"];
export type PhaseView = components["schemas"]["PhaseView"];
export type TicketEvent = components["schemas"]["TicketEvent"];

export const ticketStates: TicketState[] = [
  "draft",
  "planning",
  "awaiting_input",
  "executing",
  "awaiting_validation",
  "validated",
  "closed",
];

// unwrap turns an openapi-fetch result into data or a thrown Error with the server's message.
export async function unwrap<T>(p: Promise<{ data?: T; error?: unknown; response: Response }>): Promise<T> {
  const { data, error, response } = await p;
  if (error !== undefined || data === undefined) {
    const msg =
      error && typeof error === "object" && "error" in error ? String((error as { error: unknown }).error) : response.statusText;
    throw new Error(msg || `request failed (${response.status})`);
  }
  return data;
}
