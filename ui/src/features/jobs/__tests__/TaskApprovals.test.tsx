import type { ReactElement, ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { PendingTaskApprovals, TaskApprovalActions } from "../TaskApprovals";

vi.mock("@/lib/auth", () => ({
  withAuthHeaders: () => ({}),
  usePrincipal: () => ({ kind: "user", subject: "operator", isScoped: false }),
}));
vi.mock("@/features/auth/namespaceView", async importOriginal => ({
  ...await importOriginal<typeof import("@/features/auth/namespaceView")>(),
  useNamespaceView: () => ({ selection: "ops" }),
}));
vi.mock("@tanstack/react-router", () => ({
  Link: ({ params, search, children }: { params: { jobId: string; runId: string }; search: { task: string }; children: ReactNode }) =>
    <a href={`/jobs/${params.jobId}/runs/${params.runId}?task=${search.task}`}>{children}</a>,
}));

const gate = {
  gate_id: "gate1", job_id: "job1", run_id: "run1", task_id: "task1", namespace: "ops",
  task_name: "deploy", approvers: ["operator"], expires_at: "2030-02-01T00:00:00Z", can_decide: true,
};
const panel = <TaskApprovalActions jobId="job1" runId="run1" taskId="task1" />;
function mount(component: ReactElement, gates = [gate]) {
  const client = new QueryClient();
  const fetch = vi.fn().mockImplementation(() => Promise.resolve(Response.json(gates)));
  vi.stubGlobal("fetch", fetch);
  render(<QueryClientProvider client={client}>{component}</QueryClientProvider>);
  return fetch;
}

afterEach(() => vi.unstubAllGlobals());

describe("task approvals", () => {
  it("links directly to a pending task within the selected namespace", async () => {
    const fetch = mount(<PendingTaskApprovals />, [gate, { ...gate, namespace: "other", task_name: "private" }]);
    expect(await screen.findByRole("link")).toHaveAttribute("href", "/jobs/job1/runs/run1?task=task1");
    expect(screen.queryByText(/private/)).toBeNull();
    expect(fetch.mock.calls[0][0]).toMatch(/\/task-approvals$/);
  });

  it("uses the server permission for this exact run", async () => {
    mount(panel, [{ ...gate, run_id: "other" }, { ...gate, can_decide: false }]);
    expect(await screen.findByText(/cannot decide/)).toBeVisible();
    expect(screen.queryByRole("button")).toBeNull();
  });

  it.each([["Approve", "approval"], ["Reject", "rejection"]])("confirms %s and refreshes the feed", async (action, noun) => {
    const fetch = mount(panel);
    fireEvent.click(await screen.findByRole("button", { name: action }));
    expect(fetch).toHaveBeenCalledTimes(1);
    fetch.mockResolvedValueOnce(new Response(null, { status: 204 })).mockResolvedValueOnce(Response.json([]));
    fireEvent.click(screen.getByRole("button", { name: "Confirm " + noun }));
    await screen.findByText(/No pending decision/);
    expect(fetch.mock.calls[1][0]).toMatch(new RegExp("/jobs/job1/runs/run1/tasks/task1/" + action.toLowerCase() + "$"));
    expect(fetch.mock.calls[1][1]).toMatchObject({ method: "POST", body: JSON.stringify({ gate_id: "gate1" }) });
  });

  it("never retries a stale decision on a replacement gate", async () => {
    const fetch = mount(panel);
    fireEvent.click(await screen.findByRole("button", { name: "Approve" }));
    fetch.mockResolvedValueOnce(new Response("stale", { status: 409 }))
      .mockResolvedValueOnce(Response.json([{ ...gate, gate_id: "gate2", approvers: ["replacement"] }]));
    fireEvent.click(screen.getByRole("button", { name: "Confirm approval" }));
    await waitFor(() => expect(screen.getByText(/replacement/)).toBeVisible());
    expect(screen.queryByText("Confirm approval")).toBeNull();
    expect(fetch).toHaveBeenCalledTimes(3);
  });
});
