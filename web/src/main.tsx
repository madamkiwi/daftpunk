import * as Tooltip from "@radix-ui/react-tooltip";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { createHashRouter, Link, Navigate, RouterProvider, useRouteError } from "react-router-dom";
import "./index.css";
import { LiveProvider } from "./live";
import { Shell } from "./components/Shell";
import { ReviewsPage } from "./pages/Reviews";
import { ReviewDetailPage } from "./pages/ReviewDetail";
import { LaterPage } from "./pages/Later";
import { TicketsPage } from "./pages/Tickets";
import { TicketDetailPage } from "./pages/TicketDetail";
import { SettingsPage } from "./pages/Settings";
import { WorkflowsPage } from "./pages/Workflows";
import { CommandCenterPage } from "./pages/CommandCenter";
import { ReportsPage } from "./pages/Reports";

// Data only refetches when the event stream says it changed, or when a page mounts.
const queryClient = new QueryClient({
  defaultOptions: { queries: { staleTime: Infinity, refetchOnWindowFocus: false, retry: 1 } },
});

function PageError() {
  const err = useRouteError();
  return (
    <div className="m-6 max-w-xl rounded-lg border border-red-400/30 bg-red-400/5 p-4">
      <h1 className="text-[15px] font-semibold text-red-200">This page hit an error</h1>
      <p className="mt-1 font-mono text-[12px] text-red-200/70">{err instanceof Error ? err.message : String(err)}</p>
      <Link to="/reviews" className="mt-3 inline-block text-[12px] text-white/60 hover:text-[#3ef08f]">
        Back to code reviews
      </Link>
    </div>
  );
}

const router = createHashRouter([
  {
    element: <Shell />,
    errorElement: <PageError />,
    children: [
      { index: true, element: <Navigate to="/reviews" replace /> },
      { path: "reviews", element: <ReviewsPage /> },
      { path: "reviews/:id", element: <ReviewDetailPage /> },
      { path: "command-center", element: <CommandCenterPage /> },
      { path: "tickets", element: <TicketsPage /> },
      { path: "tickets/:id", element: <TicketDetailPage /> },
      { path: "workflows", element: <WorkflowsPage /> },
      { path: "reports", element: <ReportsPage /> },
      { path: "my-reviews", element: <LaterPage title="My reviews" stage="a later pass of 6" /> },
      { path: "my-prs", element: <LaterPage title="My pull requests" stage="a later pass of 6" /> },
      { path: "sessions", element: <LaterPage title="Sessions" stage="a later pass of 6" /> },
      { path: "settings", element: <SettingsPage /> },
    ],
  },
]);

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <LiveProvider>
        <Tooltip.Provider>
          <RouterProvider router={router} />
        </Tooltip.Provider>
      </LiveProvider>
    </QueryClientProvider>
  </StrictMode>,
);
