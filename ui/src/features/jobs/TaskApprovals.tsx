import { useState } from "react";
import { Link } from "@tanstack/react-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { filterByNamespace, useNamespaceView } from "@/features/auth/namespaceView";
import { api, type TaskApproval } from "@/lib/api";
import { usePrincipal } from "@/lib/auth";
import { formatUTCTimestamp } from "@/lib/utils";

function useTaskApprovals() {
  const principal = usePrincipal();
  return useQuery({
    queryKey: ["task-approvals", principal.kind, principal.stableId ?? principal.subject],
    queryFn: api.getTaskApprovals,
    enabled: !!principal.subject,
    refetchInterval: 15_000,
    retry: false,
  });
}

export function PendingTaskApprovals() {
  const { selection } = useNamespaceView();
  const { data, isError } = useTaskApprovals();
  if (isError) return <p role="alert">Could not load pending task approvals.</p>;
  const pending = filterByNamespace(data ?? [], selection);
  if (!pending.length) return null;
  return (
    <section aria-label="Pending task approvals" className="rounded-md border border-border bg-card px-4 py-3">
      <h2 className="text-sm font-medium">Pending task approvals ({pending.length})</h2>
      <ul className="mt-2 max-h-48 divide-y divide-border overflow-auto">
        {pending.map(gate => (
          <li key={gate.gate_id}>
            <Link
              to="/jobs/$jobId/runs/$runId"
              params={{ jobId: gate.job_id, runId: gate.run_id }}
              search={{ task: gate.task_id }}
              className="flex flex-wrap justify-between gap-2 py-2 text-xs hover:underline"
            >
              <span className="break-all">{gate.namespace} / {gate.task_name} · run {gate.run_id.slice(0, 8)}</span>
              <span>Expires {formatUTCTimestamp(gate.expires_at)}</span>
            </Link>
          </li>
        ))}
      </ul>
    </section>
  );
}

export function TaskApprovalActions({ jobId, runId, taskId }: { jobId: string; runId: string; taskId: string }) {
  const { data, isLoading, isError } = useTaskApprovals();
  if (isLoading) return <p className="p-3 text-sm">Loading approval…</p>;
  if (isError) return <p className="p-3 text-sm" role="alert">Could not load task approval.</p>;
  const gate = data?.find(item => item.job_id === jobId && item.run_id === runId && item.task_id === taskId);
  return gate ? <Decision key={gate.gate_id} gate={gate} /> : <p className="p-3 text-sm">No pending decision available.</p>;
}

function Decision({ gate }: { gate: TaskApproval }) {
  const client = useQueryClient();
  const [choice, setChoice] = useState<"approve" | "reject" | null>(null);
  const decision = useMutation({
    mutationFn: (action: "approve" | "reject") => api.decideTaskApproval(gate, action),
    retry: false,
    onSuccess: (_, action) => toast.success(action === "approve" ? "Task approved" : "Task rejected"),
    onError: (error: Error) => toast.error(`Decision failed: ${error.message}`),
    onSettled: async () => {
      setChoice(null);
      await Promise.all([
        client.invalidateQueries({ queryKey: ["task-approvals"] }),
        client.invalidateQueries({ queryKey: ["job", gate.job_id, "runs", gate.run_id] }),
      ]);
    },
  });
  return (
    <section aria-label="Task approval" className="space-y-2 border-b border-border p-3 text-sm">
      <p className="break-words">Approvers {gate.approvers.join(", ")}</p>
      <p className="text-xs text-text-2">Expires {formatUTCTimestamp(gate.expires_at)}</p>
      {!gate.can_decide ? <p>You cannot decide this request.</p> : (
        <div className="flex flex-wrap items-center gap-2">
          {choice ? <>
            <span className="break-all">{choice === "approve" ? "Allow" : "Reject"} {gate.task_name}?</span>
            <Button size="sm" variant={choice === "reject" ? "destructive" : "default"}
              disabled={decision.isPending || decision.isSuccess} onClick={() => decision.mutate(choice)}>
              Confirm {choice === "approve" ? "approval" : "rejection"}
            </Button>
            <Button size="sm" variant="outline" disabled={decision.isPending} onClick={() => setChoice(null)}>Cancel</Button>
          </> : <>
            <Button size="sm" disabled={decision.isPending || decision.isSuccess} onClick={() => setChoice("approve")}>Approve</Button>
            <Button size="sm" variant="destructive" disabled={decision.isPending || decision.isSuccess} onClick={() => setChoice("reject")}>Reject</Button>
          </>}
        </div>
      )}
    </section>
  );
}
