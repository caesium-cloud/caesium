import { mergeRetriedRun } from "./run-updates";
import { JobRunNavigation } from "./JobRunNavigation";
import { RunIdentity } from "./RunIdentity";
import { RunPicker } from "./RunPicker";
import { useEffect, useMemo, useState } from "react";
import { useNavigate, useParams } from "@tanstack/react-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ChevronDown, ChevronRight } from "lucide-react";
import { toast } from "sonner";
import { NotFoundState } from "@/components/not-found-state";
import { Duration } from "@/components/duration";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Skeleton } from "@/components/ui/skeleton";
import { StatusBadge } from "@/components/ui/status-badge";
import { Kbd } from "@/components/ui/kbd";
import { RunAssertionPanels } from "@/features/datasets/DataAssertionsPanel";
import { useSyncRunAssertions } from "@/features/datasets/useDataAssertions";
import { HoldSkipReason } from "@/features/datasets/HoldSkipReason";
import { IncidentRibbon } from "@/features/incidents/IncidentRibbon";
import { RunDataEvidence, RunExternalExecutions } from "@/features/connectors/RelationshipsPanel";
import { INCIDENT_EVENT_TYPES } from "@/features/incidents/incident-utils";
import { useDagHeight } from "@/hooks/useDagHeight";
import { api, type Atom, type Incident, type JobRun, type JobTask, type TaskRun } from "@/lib/api";
import { usePrincipal } from "@/lib/auth";
import { canActIn, canReadConnectors, canReplayRuns, isInsufficientAccessError, requiresRoleReason, retryUnlessDenied } from "@/features/auth/access";
import { JobAccessDenied } from "@/features/auth/JobAccessDenied";
import { events, type CaesiumEvent } from "@/lib/events";
import { formatUTCTimestamp, shortId } from "@/lib/utils";
import { getRunCacheStats, isTerminalRunStatus, mergeTerminalRunUpdate } from "./cache-utils";
import { rerunParams } from "./rerun-params";
import { CallbackRunsSection } from "./CallbackRunsSection";
import { DagCounters } from "./DagCounters";
import { JobDAG } from "./JobDAG";
import { ReceiptPanel } from "./ReceiptPanel";
import { RunLineageDatasets } from "./RunLineageDatasets";
import { ReplayDialog } from "./ReplayDialog";
import { RunCacheSummary } from "./RunCacheSummary";
import { RunProposalSummary } from "./RunProposalSummary";
import { RunTimeline } from "./RunTimeline";
import { TaskDetailPanel } from "./TaskDetailPanel";

function cancelRoleReason(jobNamespace?: string, runNamespace?: string): string {
  if (jobNamespace && runNamespace && jobNamespace !== runNamespace) {
    return `Requires operator role in ${jobNamespace} and ${runNamespace}`;
  }
  return requiresRoleReason("operator", runNamespace || jobNamespace);
}

const COMPARE_RUN_PICKER_LIMIT = 50;
const EMPTY_ATOMS: Record<string, Atom> = {};

// Cancel is not a task failure: unfinished tasks, including cleanup steps a
// tolerant trigger rule would run after a failure, are cancelled with the run.
// The failure policy is unchanged. Already-recorded logs and outcomes stay.
const cancelRunExplanation =
  "This cancels only this run. Cancellation is not a task failure. Tasks that have not finished are cancelled with the run, including cleanup steps that would run under a tolerant trigger rule (all_done, always, one_success, or all_failed) after a failure. The failure policy is unchanged. Logs and outcomes already recorded stay on the finished tasks.";

export function RunDetailPage({ initialTaskId }: { initialTaskId?: string } = {}) {
  const { jobId, runId } = useParams({ strict: false }) as { jobId: string; runId: string };
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const [selectedTaskId, setSelectedTaskId] = useState<string | null>(initialTaskId ?? null);
  const [streamHealthy, setStreamHealthy] = useState(events.isHealthy());
  const [timelineOpen, setTimelineOpen] = useState(true);
  const [reproducibilityOpen, setReproducibilityOpen] = useState(false);
  const [replayDialogOpen, setReplayDialogOpen] = useState(false);
  const [cancelDialogOpen, setCancelDialogOpen] = useState(false);
  const [compareOpen, setCompareOpen] = useState(false);
  const principal = usePrincipal();
  // Atom metadata is global, requiring the same cluster authority as connector
  // reads. Anonymous access preserves the existing auth-disabled local mode.
  const canReadGlobalAtoms = canReadConnectors(principal) ||
    (principal.kind === null && principal.subject === null && principal.role === null);

  const { data: job, error: jobError } = useQuery({
    queryKey: ["job", jobId],
    queryFn: () => api.getJob(jobId),
    retry: retryUnlessDenied,
  });

  const { data: run, isLoading: isLoadingRun, error: runError } = useQuery({
    queryKey: ["job", jobId, "runs", runId],
    queryFn: () => api.getJobRun(jobId, runId),
    retry: retryUnlessDenied,
    // SSE is immediate; polling reconciles missed events across cluster replicas.
    // A denied run (a moved job's history in a namespace outside the grants) never changes.
    refetchInterval: (query) => (isInsufficientAccessError(query.state.error) ? false : streamHealthy ? 5000 : 3000),
  });

  // The recorded assertion results follow whatever the run's tasks show,
  // whether an event or a poll delivered it.
  useSyncRunAssertions(jobId, runId, run?.tasks);

  const receiptQuery = useQuery({
    queryKey: ["job", jobId, "runs", runId, "receipt"],
    queryFn: () => api.getReceipt(jobId, runId),
    enabled: isTerminalRunStatus(run?.status),
    staleTime: 15_000,
    retry: false,
  });

  const { data: dag, isLoading: isLoadingDAG } = useQuery({
    queryKey: ["job", jobId, "dag"],
    queryFn: () => api.getJobDAG(jobId),
  });

  const { data: tasks, isLoading: isLoadingTasks } = useQuery({
    queryKey: ["job", jobId, "tasks"],
    queryFn: () => api.getJobTasks(jobId),
  });

  const { data: jobRuns, isLoading: isLoadingJobRuns } = useQuery({
    queryKey: ["job", jobId, "runs", { limit: COMPARE_RUN_PICKER_LIMIT }],
    queryFn: () => api.getJobRuns(jobId, { limit: COMPARE_RUN_PICKER_LIMIT }),
  });

  const { data: atoms, error: atomsError } = useQuery({
    queryKey: ["atoms"],
    queryFn: api.getAtoms,
    enabled: canReadGlobalAtoms,
    select: (data) => {
      const map: Record<string, Atom> = {};
      data.forEach((atom) => {
        map[atom.id] = atom;
      });
      return map;
    },
  });
  const atomsUnavailable = !canReadGlobalAtoms || !!atomsError;
  const effectiveAtoms = atomsUnavailable ? EMPTY_ATOMS : atoms ?? EMPTY_ATOMS;

  const { data: features } = useQuery({
    queryKey: ["system-features"],
    queryFn: api.getSystemFeatures,
    staleTime: 60_000,
  });

  const { data: runIncidentList } = useQuery({
    queryKey: ["incidents", "job", jobId],
    queryFn: () => api.getIncidents({ job_id: jobId, limit: 200 }),
    enabled: features?.agent_remediation_enabled === true,
    refetchInterval: 30_000,
  });

  // The global atom catalog is optional presentation metadata. Authorized job
  // DAG/task/run reads still provide task selection and execution evidence.
  const isLoading = isLoadingRun || isLoadingDAG || isLoadingTasks;
  const [dagContainerRef, dagHeight] = useDagHeight(isLoading);

  const handleTaskSelect = (taskId: string) => setSelectedTaskId((prev) => (prev === taskId ? null : taskId));

  useEffect(() => {
    if (!runId || !jobId) return;

    const onConnection = (healthy: boolean) => setStreamHealthy(healthy);
    const onEvent = (e: CaesiumEvent) => {
      if (e.job_id && e.job_id !== jobId) return;
      if (e.run_id && e.run_id !== runId) return;

      queryClient.setQueryData(["job", jobId, "runs", runId], (old: JobRun | undefined) => {
        if (!old) return old;

        if (e.type === "run_completed" || e.type === "run_succeeded" || e.type === "run_terminal" || e.type === "run_cancelled") {
          const finalRun = e.payload as JobRun;
          if (finalRun?.tasks) return mergeTerminalRunUpdate(old, finalRun);
          if (finalRun?.id && finalRun.id !== old.id) return old;
          return { ...old, ...finalRun, status: finalRun?.status ?? (e.type === "run_terminal" || e.type === "run_cancelled" ? old.status : "succeeded") };
        }

        if (e.type === "run_failed") {
          const failedRun = e.payload as JobRun | undefined;
          return failedRun?.id === old.id ? mergeTerminalRunUpdate(old, { ...old, ...failedRun, status: "failed" }) : { ...old, status: "failed" };
        }

        if (e.type === "run_retried") {
          return mergeRetriedRun(old, e.payload as JobRun | undefined);
        }

        if (e.type.startsWith("task_")) {
          if (isTerminalRunStatus(old.status)) return old;
          const taskUpdate = e.payload as TaskRun | undefined;
          const taskID = taskUpdate?.task_id || e.task_id;
          if (!taskID) return old;

          const updatedTasks = [...(old.tasks || [])];
          const existingIndex = updatedTasks.findIndex((task) => task.task_id === taskID);
          const nextStatus =
            e.type === "task_started"
              ? "running"
              : e.type === "task_succeeded"
                ? "succeeded"
                : e.type === "task_failed"
                  ? "failed"
                  : e.type === "task_skipped"
                    ? "skipped"
                    : e.type === "task_retrying"
                      ? "pending"
                      : e.type === "task_cached"
                        ? "cached"
                        : taskUpdate?.status || "pending";

          if (existingIndex >= 0) {
            updatedTasks[existingIndex] = {
              ...updatedTasks[existingIndex],
              ...taskUpdate,
              status: nextStatus,
            };
          } else {
            queryClient.invalidateQueries({ queryKey: ["job", jobId, "runs", runId] });
            updatedTasks.push({
              id: taskID,
              job_run_id: runId,
              task_id: taskID,
              atom_id: taskUpdate?.atom_id || "",
              engine: taskUpdate?.engine || "",
              image: taskUpdate?.image || "",
              command: taskUpdate?.command || [],
              status: nextStatus,
              created_at: new Date().toISOString(),
              updated_at: new Date().toISOString(),
              ...taskUpdate,
            });
          }

          const summary = getRunCacheStats({ ...old, tasks: updatedTasks });
          return {
            ...old,
            tasks: updatedTasks,
            cache_hits: summary.cacheHits,
            executed_tasks: summary.executedTasks,
            total_tasks: summary.totalTasks,
          };
        }

        return old;
      });
      if (e.type === "run_retried") {
        queryClient.invalidateQueries({ queryKey: ["job", jobId, "runs", runId], exact: true });
        queryClient.invalidateQueries({ queryKey: ["job", jobId, "runs", runId, "receipt"] });
        queryClient.invalidateQueries({ queryKey: ["job", jobId, "runs", runId, "why"] });
      }
    };

    events.subscribeConnection(onConnection);
    ["run_started", "run_retried", "run_completed", "run_failed", "run_terminal", "run_cancelled", "task_started", "task_succeeded", "task_failed", "task_skipped", "task_retrying", "task_cached"].forEach(
      (type) => events.subscribe(type, onEvent),
    );

    return () => {
      events.unsubscribeConnection(onConnection);
      ["run_started", "run_retried", "run_completed", "run_failed", "run_terminal", "run_cancelled", "task_started", "task_succeeded", "task_failed", "task_skipped", "task_retrying", "task_cached"].forEach(
        (type) => events.unsubscribe(type, onEvent),
      );
    };
  }, [jobId, runId, queryClient]);

  useEffect(() => {
    if (features?.agent_remediation_enabled !== true) return;
    const onIncidentEvent = (e: CaesiumEvent) => {
      if (e?.job_id && e.job_id !== jobId) return;
      queryClient.invalidateQueries({ queryKey: ["incidents", "job", jobId] });
    };
    INCIDENT_EVENT_TYPES.forEach((type) => events.subscribe(type, onIncidentEvent));
    return () => {
      INCIDENT_EVENT_TYPES.forEach((type) => events.unsubscribe(type, onIncidentEvent));
    };
  }, [features?.agent_remediation_enabled, jobId, queryClient]);

  const taskMetadata = useMemo(() => {
    const metadata: Record<string, { status: string; started_at?: string; completed_at?: string; error?: string; rate_limit_retry_after?: string }> = {};
    run?.tasks?.forEach((task) => {
      metadata[task.task_id] = {
        status: task.status,
        started_at: task.started_at,
        completed_at: task.completed_at,
        error: task.error,
        rate_limit_retry_after: task.rate_limit_retry_after,
      };
    });
    return metadata;
  }, [run]);

  const taskDefinitions = useMemo(() => {
    const map: Record<string, JobTask> = {};
    tasks?.forEach((task) => {
      map[task.id] = task;
    });
    return map;
  }, [tasks]);

  const runTasks = useMemo(() => {
    const map: Record<string, TaskRun> = {};
    run?.tasks?.forEach((task) => {
      map[task.task_id] = task;
    });
    return map;
  }, [run?.tasks]);

  const compareRuns = useMemo(() => {
    return (jobRuns?.runs ?? [])
      .filter((candidate) => candidate.id !== runId)
      .sort((a, b) => {
        const aTime = runSortTimestamp(a);
        const bTime = runSortTimestamp(b);
        if (aTime !== bTime) return bTime - aTime;
        return b.id.localeCompare(a.id);
      })
      .slice(0, COMPARE_RUN_PICKER_LIMIT);
  }, [jobRuns, runId]);

  const runIncidents = useMemo(
    () =>
      (runIncidentList?.incidents ?? []).filter(
        (incident) => incident.run_id === runId || incident.remediation_target_run_id === runId,
      ),
    [runIncidentList?.incidents, runId],
  );

  const triggerMutation = useMutation({
    mutationFn: ({ jobId: triggeredJobId, params }: { jobId: string; params?: Record<string, string> }) =>
      api.triggerJob(triggeredJobId, params ? { params } : undefined),
    onSuccess: (newRun, { jobId: triggeredJobId }) => {
      toast.success("Job triggered");
      queryClient.invalidateQueries({ queryKey: ["job", triggeredJobId, "runs"] });
      if (newRun?.id) {
        navigate({ to: "/jobs/$jobId/runs/$runId", params: { jobId: triggeredJobId, runId: newRun.id } });
      }
    },
    onError: (err: Error) => toast.error(`Failed to trigger: ${err.message}`),
  });

  const cancelMutation = useMutation({
    mutationFn: () => api.cancelRun(jobId, runId),
    onSuccess: (cancelled) => {
      toast.success("Run cancelled");
      queryClient.setQueryData(["job", jobId, "runs", runId], (old: JobRun | undefined) => {
        if (!old) return cancelled;
        return { ...old, ...cancelled, tasks: cancelled.tasks?.length ? cancelled.tasks : old.tasks };
      });
      queryClient.invalidateQueries({ queryKey: ["job", jobId, "runs", runId] });
      setCancelDialogOpen(false);
    },
    onError: (err: Error) => toast.error(err.message || "Failed to cancel run"),
  });

  useEffect(() => {
    const shortcuts: Record<string, string> = { c: '[data-testid="run-compare-trigger"]', a: '[data-testid="all-runs-link"]', p: '[data-testid="run-replay-trigger"]', r: '[data-testid="run-rerun-trigger"]' };
    const onKey = (event: KeyboardEvent) => {
      const target = event.target as HTMLElement;
      const rerun = event.altKey && event.code === "KeyR";
      if (event.defaultPrevented || event.repeat || event.ctrlKey || event.metaKey || (event.altKey && !rerun) || target.closest('input, textarea, select, [contenteditable="true"], [role="dialog"], [role="menu"]')) return;
      const selector = rerun ? shortcuts.r : event.key === "r" ? undefined : shortcuts[event.key];
      if (selector && !document.querySelector('[role="dialog"]')) {
        const control = document.querySelector<HTMLElement>(selector);
        if (control && !control.hasAttribute('disabled')) {
          event.preventDefault();
          if (selector === shortcuts.c) setCompareOpen(true);
          else control.click();
        }
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, []);

  // The job read is denied (deep link outside the grants) or, for a moved job, the
  // run was persisted in a namespace outside them: both answer 403, handled before
  // the loading and not-found fallbacks.
  if (isInsufficientAccessError(jobError) || isInsufficientAccessError(runError)) {
    return <JobAccessDenied />;
  }

  if (isLoading) {
    return (
      <div className="space-y-4 p-8">
        <Skeleton className="h-8 w-[220px]" />
        <Skeleton className="h-[400px] w-full" />
      </div>
    );
  }

  if (!run) {
    return (
      <NotFoundState
        title="Run not found"
        subtitle="The requested run could not be found or is no longer available."
      />
    );
  }

  const selectedTask = selectedTaskId ? taskDefinitions[selectedTaskId] : undefined;
  const selectedRunTask = selectedTaskId ? runTasks[selectedTaskId] : undefined;
  const selectedTaskIncidents = selectedTaskId
    ? runIncidents.filter((incident) => incidentMatchesTask(incident, selectedTaskId, selectedTask?.name))
    : [];
  const isLive = run.status === "running";
  // Replay runs in the job's current namespace (runner there) from a baseline
  // the caller can read (viewer in the run's persisted namespace).
  const canLaunchReplay = canReplayRuns(principal, job?.namespace) && canActIn(principal, "viewer", run.namespace);
  const replayGateReason = canLaunchReplay ? undefined : requiresRoleReason("runner", job?.namespace);
  const canRerun = canActIn(principal, "runner", job?.namespace);
  const canCancel = canActIn(principal, "operator", job?.namespace, run.namespace);
  const cancelGateReason = canCancel ? undefined : cancelRoleReason(job?.namespace, run.namespace);
  const compareDisabledReason = isLoadingJobRuns
    ? "Loading runs to compare"
    : compareRuns.length === 0
      ? "No other runs to compare"
      : undefined;
  const callbackRuns = run.callbacks ?? [];

  return (
    <div className="space-y-5">
      {/* Header */}
      <div className="space-y-4">
        <div>
          <div className="flex flex-wrap items-center gap-x-7 gap-y-2">
            <h1 data-testid="run-heading" className="min-w-0 basis-full [overflow-wrap:anywhere] text-2xl font-bold text-text-1">{job?.alias || run.job_alias || "pipeline"}</h1>
            <RunIdentity run={run} />
          </div>
          <div className="mt-3 flex flex-wrap items-center gap-x-7 gap-y-2 text-xs text-text-3">
            <span>elapsed <Duration start={run.started_at} end={run.completed_at} /></span>
            <span>trigger {run.trigger_type || "manual"}</span>
            <span title="Completed includes succeeded, cached, failed, skipped, and cancelled tasks; blocked tasks remain separate.">tasks {(run.tasks ?? []).filter(task => ["succeeded", "completed", "cached", "failed", "skipped", "cancelled"].includes(task.status)).length}/{run.tasks?.length ?? 0} completed</span>
            <span>receipt {isLive || receiptQuery.isPending ? "pending" : receiptQuery.data ? "available" : "unavailable"}</span>
          </div>
        </div>

        <JobRunNavigation jobId={jobId} active="run" trailing={<RunPicker jobId={jobId} currentRun={run} runs={jobRuns?.runs} isLoading={isLoadingJobRuns} />} />

        <DagCounters tasks={run.tasks} runStatus={run.status} />

        {/* Action cluster */}
        <div className="flex flex-wrap items-center gap-x-5 gap-y-3 border-t border-border pt-3">
          <div className="flex flex-wrap items-center gap-2" aria-label="Run navigation">
          <DropdownMenu open={compareOpen} onOpenChange={setCompareOpen}>
            <DropdownMenuTrigger asChild>
              <Button
                variant="outline"
                size="sm"
                className="h-8 text-xs"
                disabled={isLoadingJobRuns || compareRuns.length === 0}
                data-testid="run-compare-trigger"
                title={compareDisabledReason}
              >
                Compare to run… <Kbd>c</Kbd>
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-72">
              {compareRuns.map((candidate) => (
                <DropdownMenuItem
                  key={candidate.id}
                  data-testid="run-compare-option"
                  className="flex items-center justify-between gap-3"
                  onSelect={() =>
                    navigate({
                      to: "/jobs/$jobId/runs/$runId/diff",
                      params: { jobId, runId },
                      search: { to: candidate.id },
                    })
                  }
                >
                  <div className="min-w-0">
                    <div className="truncate text-xs">run started {formatRunTimestamp(candidate)}</div>
                    <div className="truncate text-[11px] text-text-3">
                      <span title={candidate.id}>{shortId(candidate.id)}</span>
                    </div>
                  </div>
                  <StatusBadge status={candidate.status} size="sm" />
                </DropdownMenuItem>
              ))}
            </DropdownMenuContent>
          </DropdownMenu>

          </div>
          <div className="flex flex-wrap items-center gap-2" aria-label="Run execution actions">
          {canLaunchReplay ? (
            <Button
              variant="outline"
              size="sm"
              className="h-8 text-xs"
              onClick={() => setReplayDialogOpen(true)}
              data-testid="run-replay-trigger"
              title="Configure a replay using this run as the baseline"
            >
              Replay… <Kbd>p</Kbd>
            </Button>
          ) : (
            <span className="inline-flex" title={replayGateReason}>
              <Button
                variant="outline"
                size="sm"
                className="h-8 text-xs"
                disabled
                title={replayGateReason}
                aria-describedby="run-replay-gate-reason"
                data-testid="run-replay-trigger"
              >
                  Replay… <Kbd>p</Kbd>
              </Button>
              <span
                id="run-replay-gate-reason"
                className="sr-only"
                data-testid="run-replay-gate-reason"
              >
                {replayGateReason}
              </span>
            </span>
          )}
          <Button
            variant="outline"
            size="sm"
            className="h-8 text-xs"
            onClick={() => {
              const params = rerunParams(run.params);
              triggerMutation.mutate({ jobId, params });
            }}
            title={canRerun ? "Start a new run with the same parameters" : requiresRoleReason("runner", job?.namespace)}
            data-testid="run-rerun-trigger"
            disabled={triggerMutation.isPending || !canRerun}
          >
            {triggerMutation.isPending ? "Re-running…" : "Re-run"} <Kbd>Alt R</Kbd>
          </Button>
          {isLive && (canCancel ? (
            <Button
              variant="outline"
              size="sm"
              className="h-8 text-xs border-danger/30 text-danger hover:bg-danger/10"
              onClick={() => setCancelDialogOpen(true)}
              data-testid="run-cancel-trigger"
              title="Cancel this running run"
            >
              Cancel
            </Button>
          ) : (
            <span className="inline-flex" title={cancelGateReason}>
              <Button
                variant="outline"
                size="sm"
                className="h-8 text-xs border-danger/30 text-danger hover:bg-danger/10"
                disabled
                title={cancelGateReason}
                aria-describedby="run-cancel-gate-reason"
                data-testid="run-cancel-trigger"
              >
                Cancel
              </Button>
              <span id="run-cancel-gate-reason" className="sr-only" data-testid="run-cancel-gate-reason">
                {cancelGateReason}
              </span>
            </span>
          ))}
          </div>
        </div>
      </div>

      {cancelDialogOpen ? (
        <Dialog open={cancelDialogOpen} onOpenChange={setCancelDialogOpen}>
          <DialogContent data-testid="run-cancel-dialog">
            <DialogHeader>
              <DialogTitle>Cancel this run?</DialogTitle>
              <DialogDescription>{cancelRunExplanation}</DialogDescription>
            </DialogHeader>
            <DialogFooter>
              <Button
                variant="outline"
                size="sm"
                className="h-8 text-xs"
                onClick={() => setCancelDialogOpen(false)}
                data-testid="run-cancel-dismiss"
              >
                Keep running
              </Button>
              <Button
                variant="outline"
                size="sm"
                className="h-8 text-xs border-danger/30 text-danger hover:bg-danger/10"
                disabled={cancelMutation.isPending}
                onClick={() => cancelMutation.mutate()}
                data-testid="run-cancel-confirm"
              >
                {cancelMutation.isPending ? "Cancelling…" : "Cancel run"}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      ) : null}

      {replayDialogOpen ? (
        <ReplayDialog
          jobId={jobId}
          baselineRunId={runId}
          namespace={job?.namespace}
          open={replayDialogOpen}
          onOpenChange={setReplayDialogOpen}
        />
      ) : null}

      <HoldSkipReason reason={run.tasks?.find((task) => task.error?.startsWith("dataset_hold:"))?.error ?? run.skip_reason} />
      <RunDataEvidence jobId={jobId} freshnessEnabled={features?.freshness_enabled === true} onOpenReceipt={() => setReproducibilityOpen(true)} />
      <RunExternalExecutions jobId={jobId} runId={runId} />
      <RunLineageDatasets jobId={jobId} runId={runId} runStatus={run.status} />
      <RunAssertionPanels jobId={jobId} runId={runId} tasks={run.tasks ?? []} live={isLive} />
      {/* Cache summary */}
      <div className="flex items-center gap-4">
        <RunCacheSummary run={run} />
      </div>

      <IncidentRibbon
        incidents={runIncidents}
        label="Run incident"
        testId="run-incident-ribbon"
      />

      {/* Gantt timeline */}
      <div data-testid="run-execution-timeline-section" className="rounded-lg border border-border bg-midnight overflow-hidden">
        <button
          type="button"
          className="flex w-full items-center gap-2 px-4 py-2.5 text-left border-b border-border/50 hover:bg-obsidian/30 transition-colors"
          onClick={() => setTimelineOpen((o) => !o)}
          aria-expanded={timelineOpen}
          aria-controls="run-execution-timeline-body"
        >
          {timelineOpen ? (
            <ChevronDown className="h-3.5 w-3.5 text-text-3" />
          ) : (
            <ChevronRight className="h-3.5 w-3.5 text-text-3" />
          )}
          <span className="text-[11px] font-bold lowercase text-text-3">
            Execution timeline
          </span>
          {isLive && (
            <StatusBadge status="running" label="live" size="sm" />
          )}
          <span className="ml-auto text-[11px] text-text-3">
            {run.tasks?.length ?? 0} tasks
          </span>
        </button>
        {timelineOpen && (
          <div id="run-execution-timeline-body" className="p-4">
            {run.tasks && run.tasks.length > 0 ? (
              <RunTimeline tasks={run.tasks} taskDefinitions={taskDefinitions} runStartedAt={run.started_at} runStatus={run.status} runCompletedAt={run.completed_at} />
            ) : (
              <div className="text-[12px] text-text-3 py-4 text-center">
                No task execution data yet.
              </div>
            )}
          </div>
        )}
      </div>

      {/* Interactive DAG with task selection */}
      <div id="run-interactive-dag-section" data-testid="run-interactive-dag-section" className="overflow-hidden rounded-md border border-border/50 bg-card">
        <div className="flex items-center gap-2 border-b border-border/50 px-4 py-2.5">
          <span className="text-[11px] font-bold lowercase text-text-3">
            graph
          </span>
          <span className="ml-auto text-[11px] text-text-3">
            {dag?.nodes?.length ?? 0} nodes
          </span>
        </div>
        {atomsUnavailable && <p className="px-4 py-2 text-xs text-text-3">Global atom metadata is unavailable. Select a task to inspect this run's permitted logs, outputs and data assertions.</p>}
        <div
          ref={dagContainerRef}
          data-testid="run-dag-canvas-viewport"
          className="relative overflow-hidden bg-card"
          style={{ height: dagHeight ? `${dagHeight}px` : "600px" }}
        >
          {dag ? (
            <JobDAG
              dag={dag}
              runStatus={run?.status}
              runCompletedAt={run?.completed_at}
              atoms={effectiveAtoms}
              taskDefinitions={taskDefinitions}
              runStartedAt={run.started_at}
              taskMetadata={taskMetadata}
              taskRunData={runTasks}
              onNodeClick={handleTaskSelect}
              selectedTaskId={selectedTaskId}
            />
          ) : null}

          {selectedTaskId ? (
            <TaskDetailPanel
              key={selectedTaskId}
              taskId={selectedTaskId}
              task={selectedTask}
              runStatus={run?.status}
              runCompletedAt={run?.completed_at}
              runTask={selectedRunTask}
              taskType={dag?.nodes?.find((n) => n.id === selectedTaskId)?.type}
              jobId={jobId}
              runId={runId}
              jobNamespace={job?.namespace}
              runNamespace={run.namespace}
              incidents={selectedTaskIncidents}
              onClose={() => setSelectedTaskId(null)}
            />
          ) : null}
        </div>
      </div>

      <RunProposalSummary tasks={run.tasks} taskDefinitions={taskDefinitions} onSelectTask={handleTaskSelect} />

      {callbackRuns.length > 0 ? <CallbackRunsSection callbacks={callbackRuns} /> : null}

      {/* Run parameters */}
      {run.params && Object.keys(run.params).length > 0 ? (
        <Card>
          <CardHeader className="pb-3">
            <CardTitle className="text-sm">Run Parameters</CardTitle>
          </CardHeader>
          <CardContent className="grid gap-2 md:grid-cols-2">
            {Object.entries(run.params).map(([key, value]) => (
              <div key={key}>
                <div className="text-[11px] lowercase text-text-3">{key}</div>
                <div className="text-sm text-text-1">{value}</div>
              </div>
            ))}
          </CardContent>
        </Card>
      ) : null}

      <div id="run-reproducibility-section" data-testid="run-reproducibility-section" className="overflow-hidden rounded-md border border-border/50 bg-card">
        <button
          type="button"
          className="flex w-full items-center gap-2 px-4 py-2.5 text-left hover:bg-obsidian/30 transition-colors"
          onClick={() => setReproducibilityOpen((open) => !open)}
          aria-expanded={reproducibilityOpen}
          aria-controls="run-reproducibility-body"
          data-testid="run-reproducibility-toggle"
        >
          {reproducibilityOpen ? (
            <ChevronDown className="h-3.5 w-3.5 text-text-3" />
          ) : (
            <ChevronRight className="h-3.5 w-3.5 text-text-3" />
          )}

          <span className="text-[11px] font-bold lowercase text-text-3">
            Reproducibility
          </span>
          <span className="ml-auto text-[11px] text-text-3">Receipt</span>
        </button>
        {reproducibilityOpen ? (
          <div id="run-reproducibility-body" className="border-t border-border/50 p-4">
            <ReceiptPanel jobId={jobId} runId={runId} />
          </div>
        ) : null}
      </div>
    </div>
  );
}

function incidentMatchesTask(incident: Incident, taskId: string, taskName?: string): boolean {
  return incident.task_id === taskId || incident.task_name === taskId || Boolean(taskName && incident.task_name === taskName);
}

function runSortTimestamp(run: JobRun): number {
  const parsed = parseTimestamp(run.started_at) ?? parseTimestamp(run.created_at);
  return parsed ?? Number.NEGATIVE_INFINITY;
}

function formatRunTimestamp(run: JobRun): string {
  const parsed = parseTimestamp(run.started_at) ?? parseTimestamp(run.created_at);
  return parsed !== undefined ? formatUTCTimestamp(parsed, "Unknown start time") : "Unknown start time";
}

function parseTimestamp(value: string | undefined): number | undefined {
  if (!value) return undefined;
  const timestamp = new Date(value).getTime();
  return Number.isFinite(timestamp) ? timestamp : undefined;
}
