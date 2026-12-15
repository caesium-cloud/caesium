import { TaskApprovalActions } from "./TaskApprovals";
import { taskPresentation } from "./task-presentation";
import { MetadataValue } from "@/components/ui/metadata-value";
import { IdChip } from "@/components/ui/id-chip";
import {
  useState,
  useEffect,
  useMemo,
  useRef,
  useCallback,
  useLayoutEffect,
  type ReactNode,
} from "react";
import { Link } from "@tanstack/react-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useVirtualizer } from "@tanstack/react-virtual";
import { X, Archive } from "lucide-react";
import { toast } from "sonner";
import { statusMeta } from "@/lib/status";
import { cn, formatDurationNs, formatKeyValueMap, formatUTCTimestamp } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { StatusGlyph, StatusBadge } from "@/components/ui/status-badge";
import { ScrollArea } from "@/components/ui/scroll-area";
import { DataAssertionsPanel } from "@/features/datasets/DataAssertionsPanel";
import { HoldSkipReason } from "@/features/datasets/HoldSkipReason";
import { IncidentRibbon } from "@/features/incidents/IncidentRibbon";
import { canActIn, requiresRoleReason } from "@/features/auth/access";
import { usePrincipal } from "@/lib/auth";
import { api, type Incident, type JobTask, type PartitionInstance, type TaskRun } from "@/lib/api";
import { LogViewer } from "./LogViewer";
import { TaskWhyView } from "./TaskWhyView";
import { ProposalPanel } from "./ProposalPanel";
import { isTaskCached } from "./cache-utils";

const PARTITION_STATUS_OPTIONS = ["succeeded", "failed", "running", "pending", "cached", "skipped"];

/**
 * Whether a run-task entry is a COLLAPSED fan-out group.
 *
 * `partition_count` is `>= 1` for every fanned task, including an expansion that
 * materialized exactly one instance (the backend sets it to `n` whenever
 * `n > 1 || partition_value !== ""`), and is omitted entirely for an unfanned
 * one. Gating on `> 1` therefore hid the partition table for N=1 groups, which
 * still have full partition identity: a value, a fingerprint, its own TaskRun
 * and its own log: and are the shape a filtered upstream produces.
 * `partition_value` is the belt-and-braces check for a payload that carries the
 * identity without the count.
 */
function isFannedTask(runTask?: TaskRun): boolean {
  return (runTask?.partition_count ?? 0) >= 1 || !!runTask?.partition_value;
}

/**
 * Every instance of a fanned task, paged to completion.
 *
 * Both the partition table and the Logs tab's instance selector read through
 * this, and an unfiltered call from either shares one react-query cache entry —
 * so opening the panel does not fetch the group twice.
 */
function usePartitionInstances(
  jobId: string,
  runId: string,
  taskId: string,
  statusFilter: string,
  enabled: boolean,
) {
  return useQuery({
    queryKey: ["partitions", jobId, runId, taskId, statusFilter],
    queryFn: () => api.getAllPartitions(jobId, runId, taskId, statusFilter || undefined),
    enabled,
  });
}

interface TaskDetailPanelProps {
  taskId: string;
  task?: JobTask;
  runTask?: TaskRun;
  taskType?: string;
  jobId: string;
  runId: string;
  /** The job's and the run's tenancy namespaces, for action gating. */
  jobNamespace?: string;
  runNamespace?: string;
  runStatus?: string;
  runCompletedAt?: string;
  incidents?: Incident[];
  onClose: () => void;
}

type TabId = "details" | "logs";

const taskPanelDefaultWidth = 680;
const taskPanelMinWidth = 520;
const taskPanelMaxWidth = 1120;
const taskPanelWidthStorageKey = "caesium.task-detail-panel.width";

export function TaskDetailPanel({
  taskId,
  task,
  runTask,
  taskType,
  jobId,
  runId,
  jobNamespace,
  runNamespace,
  runStatus,
  runCompletedAt,
  incidents = [],
  onClose,
}: TaskDetailPanelProps) {
  const queryClient = useQueryClient();
  const [activeTab, setActiveTab] = useState<TabId>("logs");
  const [isVisible, setIsVisible] = useState(false);
  const [isClosing, setIsClosing] = useState(false);
  const [panelWidth, setPanelWidth] = useState(() => getInitialPanelWidth());
  const [isResizing, setIsResizing] = useState(false);
  const panelRef = useRef<HTMLDivElement>(null);
  const returnFocusRef = useRef<HTMLElement | null>(null);
  const hostLayoutRef = useRef<{
    host: HTMLElement;
    paddingRight: string;
    transition: string;
    boxSizing: string;
  } | null>(null);
  // Tracks the pending close animation timer so stale timers can be cancelled.
  // Without this, quickly switching from task A → B could have A's timer fire
  // and call onClose after B's panel has already opened.
  const closeTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  // The slide-over owns keyboard focus while open and returns it to its node.
  useLayoutEffect(() => {
    returnFocusRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const panel = panelRef.current;
    panel?.querySelector<HTMLElement>("button")?.focus();
    return () => {
      if (panel?.contains(document.activeElement) && returnFocusRef.current?.isConnected) {
        returnFocusRef.current.focus();
      }
    };
  }, []);

  // Animate in on mount
  useLayoutEffect(() => {
    requestAnimationFrame(() => setIsVisible(true));
  }, []);

  useLayoutEffect(() => {
    const host = panelRef.current?.parentElement;
    if (!host) {
      return;
    }

    hostLayoutRef.current = {
      host,
      paddingRight: host.style.paddingRight,
      transition: host.style.transition,
      boxSizing: host.style.boxSizing,
    };
    // eslint-disable-next-line react-hooks/immutability -- imperative layout of the slide-over host
    host.style.boxSizing = "border-box";
    host.style.transition = appendTransition(host.style.transition, "padding-right 200ms ease-out");
    host.dataset.taskDetailPanelOpen = "true";

    return () => {
      const previous = hostLayoutRef.current;
      if (!previous) {
        return;
      }

      previous.host.style.paddingRight = previous.paddingRight;
      previous.host.style.transition = previous.transition;
      previous.host.style.boxSizing = previous.boxSizing;
      delete previous.host.dataset.taskDetailPanelOpen;
      hostLayoutRef.current = null;
    };
  }, []);

  useLayoutEffect(() => {
    const host = hostLayoutRef.current?.host ?? panelRef.current?.parentElement;
    if (!host) {
      return;
    }

    // eslint-disable-next-line react-hooks/immutability -- imperative DOM offset of the host in a layout effect
    host.style.paddingRight = `${panelWidth}px`;
  }, [panelWidth]);

  // Clear any pending close timer on unmount.
  useEffect(() => {
    return () => {
      if (closeTimerRef.current !== null) clearTimeout(closeTimerRef.current);
    };
  }, []);

  const handleClose = useCallback(() => {
    // Cancel any in-flight close before scheduling a new one.
    if (closeTimerRef.current !== null) clearTimeout(closeTimerRef.current);
    setIsClosing(true);
    setIsVisible(false);
    // Return focus before the outgoing panel becomes hidden. Its controls must
    // also leave the tab order during the slide-out, before they are removed.
    if (returnFocusRef.current?.isConnected) returnFocusRef.current.focus();
    // 200 ms matches the `duration-200` slide-out transition on the panel.
    closeTimerRef.current = setTimeout(() => {
      closeTimerRef.current = null;
      onClose();
    }, 200);
  }, [onClose]);

  // Close on Escape key
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") handleClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [handleClose]);

  useEffect(() => {
    const handleWindowResize = () => {
      setPanelWidth((current) => clampPanelWidth(current, window.innerWidth));
    };

    window.addEventListener("resize", handleWindowResize);
    return () => window.removeEventListener("resize", handleWindowResize);
  }, []);

  useEffect(() => {
    if (!isResizing) {
      return;
    }

    const handlePointerMove = (event: PointerEvent) => {
      setPanelWidth(clampPanelWidth(window.innerWidth - event.clientX, window.innerWidth));
    };

    const handlePointerUp = () => {
      setIsResizing(false);
    };

    window.addEventListener("pointermove", handlePointerMove);
    window.addEventListener("pointerup", handlePointerUp);

    return () => {
      window.removeEventListener("pointermove", handlePointerMove);
      window.removeEventListener("pointerup", handlePointerUp);
    };
  }, [isResizing]);

  useEffect(() => {
    persistPanelWidth(panelWidth);
  }, [panelWidth]);

  const resolvedType = taskType || "task";
  const presentation = taskPresentation(runTask ?? { status: "pending", updated_at: "" }, runStatus, runCompletedAt);
  const status = presentation.status;
  const catalogTaskId = task?.id ?? runTask?.task_id ?? taskId;
  const cached = isTaskCached(runTask);
  const fanned = isFannedTask(runTask);

  // A fanned task's instances, shared by the partition table and the Logs tab's
  // instance selector. Unfiltered, so it is the same cache entry the table uses
  // when no status filter is active.
  const instancesQuery = usePartitionInstances(jobId, runId, catalogTaskId, "", fanned);
  const instances = useMemo(() => instancesQuery.data?.partitions ?? [], [instancesQuery.data]);

  // Explicit choice from the selector or a row's "Logs" action. Null means
  // "whatever the default is", so the default keeps tracking the data as
  // instances finish and fail.
  const [selectedTaskRunId, setSelectedTaskRunId] = useState<string | null>(null);

  // Default: the first FAILED instance, because that is the one an operator
  // opened the panel to read; otherwise instance 0. The server orders instances
  // by partition_index, so `instances[0]` is index 0.
  const selectedInstance = useMemo(() => {
    if (instances.length === 0) return undefined;
    const explicit = instances.find((row) => row.task_run_id === selectedTaskRunId);
    if (explicit) return explicit;
    return instances.find((row) => row.status === "failed") ?? instances[0];
  }, [instances, selectedTaskRunId]);

  // Opening one instance's log from its row: select it, then show the Logs tab.
  const showInstanceLogs = useCallback((row: PartitionInstance) => {
    setSelectedTaskRunId(row.task_run_id);
    setActiveTab("logs");
  }, []);

  // No reset-on-task-change is needed: a selection is only honored when it
  // matches a row of the CURRENT task's instance list, and a TaskRun id is
  // unique per (run, task), so a stale id simply finds no match and the default
  // takes over.

  const principalForCache = usePrincipal();
  const mayInvalidateCache = canActIn(principalForCache, "operator", jobNamespace);
  const invalidateCacheMutation = useMutation({
    mutationFn: () => {
      if (!task?.name) {
        throw new Error("Task name unavailable");
      }
      return api.deleteTaskCache(jobId, task.name);
    },
    onSuccess: () => {
      toast.success(`Cleared cache for ${task?.name ?? taskId}`);
      queryClient.invalidateQueries({ queryKey: ["job", jobId, "cache"] });
    },
    onError: (err: Error) => {
      toast.error(`Failed to clear task cache: ${err.message}`);
    },
  });

  return (
    <div
      ref={panelRef}
      data-testid="task-detail-panel"
      inert={isClosing}
      className={cn(
        "absolute inset-y-0 right-0 z-20 flex flex-col",
        "border-l border-border bg-midnight",
        "transition-transform duration-200 ease-out",
        isVisible ? "translate-x-0" : "translate-x-full",
        isResizing ? "select-none" : "",
      )}
      style={{ width: `${panelWidth}px`, maxWidth: "90vw" }}
    >
      <div
        role="separator"
        aria-orientation="vertical"
        aria-label="Resize task panel"
        data-testid="task-detail-panel-resize-handle"
        className="absolute inset-y-0 left-0 z-10 w-2 -translate-x-1/2 cursor-col-resize"
        onPointerDown={(event) => {
          event.preventDefault();
          setIsResizing(true);
        }}
      >
        <div className="mx-auto h-full w-px bg-border/40 transition-colors hover:bg-primary/60" />
      </div>

      {/* Header */}
      <div className="flex items-center justify-between border-b border-border/60 px-4 py-3">
        <div className="flex items-center gap-3 min-w-0">
          <StatusDot status={status} />
          <div className="min-w-0">
            <h3 className="truncate text-sm font-bold text-foreground">
              {task?.name || "task"}
            </h3>
            <div className="flex items-center gap-2 mt-0.5">
              <StatusBadge status={status} label={presentation.label} size="sm" />
              <IdChip value={runTask?.id || taskId} label="task run id" />
              {resolvedType !== "task" && (
                <Badge variant="outline" className="text-[11px] px-1.5 py-0">
                  {resolvedType}
                </Badge>
              )}
            </div>
          </div>
        </div>
        <Button
          variant="ghost"
          size="icon"
          className="h-7 w-7 shrink-0 text-muted-foreground hover:text-foreground"
          onClick={handleClose}
          title="Close task panel"
          aria-label="Close task panel"
        >
          <X className="h-4 w-4" />
        </Button>
      </div>

      {presentation.note ? <p className="border-b border-border px-4 py-3 text-xs text-text-2">{presentation.note}</p> : null}
      {incidents.length > 0 ? (
        <div className="border-b border-border/60 p-3">
          <IncidentRibbon
            incidents={incidents}
            label="Task incident"
            testId="task-incident-ribbon"
          />
        </div>
      ) : null}

      {status === "awaiting_approval" && (
        <TaskApprovalActions jobId={jobId} runId={runId} taskId={catalogTaskId} />
      )}
      {/* Tab bar */}
      <div className="flex border-b border-border/60 px-2">
        <TabButton
          active={activeTab === "logs"}
          onClick={() => setActiveTab("logs")}
          label="Logs"
        />
        <TabButton
          active={activeTab === "details"}
          onClick={() => setActiveTab("details")}
          label="Details"
        />
      </div>

      {/* Content */}
      <div className="flex-1 min-h-0 overflow-hidden">
        {activeTab === "details" ? (
          <ScrollArea className="h-full">
            <div className="p-4 space-y-4">
              {runTask ? (
                <DataAssertionsPanel
                  task={runTask}
                  jobId={jobId}
                  runId={runId}
                  live={runStatus === "running"}
                />
              ) : null}
              {runTask?.gate_decision && (
                <p className="break-words text-sm">
                  Approval gate {runTask.gate_decision.replaceAll("_", " ")}
                  {runTask.gate_actor && ` by ${runTask.gate_actor}`}
                  {runTask.gate_decided_at && ` · ${formatUTCTimestamp(runTask.gate_decided_at)}`}
                </p>
              )}
              <HoldSkipReason reason={runTask?.error} />
              {/* Error banner */}
              {runTask?.error && status === "skipped" ? (
                <div className="rounded-md border border-text-3/20 bg-text-3/10 px-3 py-2.5 flex gap-3 items-start">

                  <div className="flex flex-col gap-1 min-w-0">
                    <span className="text-[11px] font-bold text-text-3 lowercase">
                      Skipped
                    </span>
                    <span className="text-xs text-text-3 leading-relaxed break-all">
                      {runTask.error}
                    </span>
                  </div>
                </div>
              ) : runTask?.error ? (
                <div data-testid="task-detail-error" className="rounded-md border border-danger/20 bg-danger/10 px-3 py-2.5 flex gap-3 items-start">
                  <span aria-hidden="true" className="cs-status-glyph cs-status-failed text-danger" />
                  <div className="flex flex-col gap-1 min-w-0">
                    <span className="text-[11px] font-bold text-danger lowercase">
                      Error
                    </span>
                    <span className="text-xs text-danger leading-relaxed break-all">
                      {runTask.error}
                    </span>
                  </div>
                </div>
              ) : null}

              {runTask?.rate_limit_retry_after ? (
                <div data-testid="task-rate-limit-indicator" className="rounded-md border border-warning/20 bg-warning/10 px-3 py-2.5 flex gap-3 items-start">

                  <div className="flex flex-col gap-1 min-w-0">
                    <span className="text-[11px] font-bold text-warning lowercase">
                      Rate limited
                    </span>
                    <span className="text-xs text-warning leading-relaxed break-all">
                      Rate-limited until {formatRetryAfter(runTask.rate_limit_retry_after)}
                    </span>
                  </div>
                </div>
              ) : null}

              {cached ? (
                <div className="rounded-md border border-cached/30 bg-cached/10 px-3 py-2.5 flex gap-3 items-start">

                  <div className="flex flex-1 flex-col gap-1 min-w-0">
                    <span className="text-[11px] font-bold text-cached lowercase">
                      Reused successful output
                    </span>
                    <span className="text-xs text-cached">
                      This task completed from cache, so no new container had to run for this step.
                    </span>
                    <div className="flex flex-wrap items-center gap-2 text-xs text-cached">
                      {runTask?.cache_origin_run_id ? (
                        <Link to="/jobs/$jobId/runs/$runId" params={{ jobId, runId: runTask.cache_origin_run_id }} className="hover:underline">
                          Source run
                        </Link>
                      ) : null}
                      {runTask?.cache_origin_run_id ? <IdChip value={runTask.cache_origin_run_id} label="source run id" /> : null}
                      {runTask?.cache_created_at ? (
                        <span>cached {formatUTCTimestamp(runTask.cache_created_at, runTask.cache_created_at)}</span>
                      ) : null}
                      {runTask?.cache_expires_at ? (
                        <span>expires {formatUTCTimestamp(runTask.cache_expires_at, runTask.cache_expires_at)}</span>
                      ) : null}
                    </div>
                  </div>
                  <Button
                    variant="destructive"
                    size="sm"
                    onClick={() => invalidateCacheMutation.mutate()}
                    disabled={invalidateCacheMutation.isPending || !task?.name || !mayInvalidateCache}
                    title={mayInvalidateCache ? undefined : requiresRoleReason("operator", jobNamespace)}
                  >
                    Invalidate
                  </Button>
                </div>
              ) : null}

              {/* Metadata grid */}
              <div className="grid grid-cols-2 gap-3">
                <MetadataCell label="Task ID" idChip value={task?.id ?? runTask?.task_id ?? taskId} mono />
                <MetadataCell label="Trigger Rule" value={task?.trigger_rule ?? "all_success"} mono />
                <MetadataCell label="Attempts" value={formatAttempts(runTask)} mono />
                <MetadataCell label="Retries" value={String(task?.retries ?? 0)} mono />
                <MetadataCell label="Retry Delay" value={formatDurationNs(task?.retry_delay)} mono />
                <MetadataCell label="Backoff" value={task?.retry_backoff ? "Enabled" : "Disabled"} />
                {runTask?.rate_limit_retry_after ? (
                  <MetadataCell label="Rate Limit" value={`rate-limited until ${formatRetryAfter(runTask.rate_limit_retry_after)}`} />
                ) : null}
                <MetadataCell label="Claimed By" value={runTask?.claimed_by || "Unclaimed"} mono />
                <MetadataCell
                  label="Node Selector"
                  value={formatKeyValueMap(
                    (task?.node_selector || runTask?.node_selector) as Record<string, unknown>,
                  )}
                />
                <MetadataCell
                  label="Outstanding Predecessors"
                  value={String(runTask?.outstanding_predecessors ?? 0)}
                  mono
                />
              </div>

              {fanned && (
                <PartitionTable
                  jobId={jobId}
                  runId={runId}
                  taskId={catalogTaskId}
                  partitionCount={runTask?.partition_count ?? 1}
                  onShowLogs={showInstanceLogs}
                  jobNamespace={jobNamespace}
                  runNamespace={runNamespace}
                />
              )}

              <TaskWhyView
                jobId={jobId}
                runId={runId}
                taskName={task?.name}
              />

              {/* Proposal (spec §5.6): rendered only when the output carries proposal_kind */}
              <ProposalPanel output={runTask?.output} />

              {/* Outputs */}
              {runTask?.output && Object.keys(runTask.output).length > 0 && (
                <div>
                  <div className="mb-1.5 text-xs font-normal lowercase text-muted-foreground">
                    Output
                  </div>
                  <div className="rounded-md border bg-muted/50 p-3 space-y-1">
                    {Object.entries(runTask.output).map(([key, value]) => (
                      <div key={key} className="flex gap-2 text-xs">
                        <span className="font-bold text-muted-foreground">{key}:</span>
                        <span className="text-foreground">{value}</span>
                      </div>
                    ))}
                  </div>
                </div>
              )}
            </div>
          </ScrollArea>
        ) : (
          <div className="flex h-full min-h-0 flex-col">
            {fanned && instances.length > 0 ? (
              <div
                data-testid="log-partition-picker"
                className="flex items-center gap-2 border-b border-border/60 px-3 py-1.5"
              >
                <span className="text-[11px] font-bold lowercase text-muted-foreground">
                  Partition
                </span>
                <select
                  data-testid="log-partition-select"
                  aria-label="Log partition"
                  value={selectedInstance?.task_run_id ?? ""}
                  onChange={(event) => setSelectedTaskRunId(event.target.value)}
                  className="min-w-0 flex-1 rounded border border-border/50 bg-card px-1.5 py-0.5 text-[11px] text-foreground focus:outline-hidden focus:ring-1 focus:ring-cyan/40"
                >
                  {instances.map((instance) => (
                    <option key={instance.task_run_id} value={instance.task_run_id}>
                      {(instance.value || `#${instance.index}`) + `: ${instance.status}`}
                    </option>
                  ))}
                </select>
              </div>
            ) : null}
            {fanned && instancesQuery.isLoading ? (
              <div className="px-3 py-3 text-[11px] text-muted-foreground">
                Loading partition instances…
              </div>
            ) : (
              <div className="min-h-0 flex-1">
                <LogViewer
                  // The instance is part of the identity of the stream: without
                  // it, switching partitions would reuse the previous mount's
                  // terminal buffer.
                  key={`${jobId}:${runId}:${taskId}:${selectedInstance?.task_run_id ?? ""}`}
                  jobId={jobId}
                  runId={runId}
                  taskId={taskId}
                  taskRunId={fanned ? selectedInstance?.task_run_id : undefined}
                  error={fanned ? selectedInstance?.error : runTask?.error}
                  status={fanned ? (selectedInstance?.status ?? status) : status}
                  sizeVersion={panelWidth}
                />
              </div>
            )}
          </div>
        )}
      </div>
    </div>
  );
}

/**
 * Virtualized, status-filterable table of a fanned task's instances.
 * Fetches independently of the parent so the status filter can refetch
 * without disturbing the rest of the detail panel.
 */
function PartitionTable({
  jobId,
  runId,
  taskId,
  partitionCount,
  onShowLogs,
  jobNamespace,
  runNamespace,
}: {
  jobId: string;
  runId: string;
  taskId: string;
  partitionCount: number;
  onShowLogs?: (row: PartitionInstance) => void;
  jobNamespace?: string;
  runNamespace?: string;
}) {
  const queryClient = useQueryClient();
  const principal = usePrincipal();
  // Partition retry is a runner action in the job's AND the run's namespace.
  const mayRetry = canActIn(principal, "runner", jobNamespace, runNamespace);
  const [statusFilter, setStatusFilter] = useState("");
  const scrollRef = useRef<HTMLDivElement>(null);

  // Paged to completion: the endpoint returns at most 1000 rows per request and
  // defaults to 100, so rendering one response was a silently truncated table.
  const { data, isLoading } = usePartitionInstances(jobId, runId, taskId, statusFilter, true);
  const rows = data?.partitions ?? [];

  // Two different totals, and they are not interchangeable. `total` counts the
  // FILTERED set the client is paging; `status_counts` is the histogram of the
  // whole group, which is the only number that still means "×N" while a filter
  // is active. partitionCount from the collapsed run payload is the fallback for
  // a server that sends neither.
  const groupTotal =
    data?.status_counts
      ? Object.values(data.status_counts).reduce((sum, n) => sum + n, 0)
      : (data?.total ?? partitionCount);
  const matchedTotal = data?.total ?? rows.length;

  // The fingerprint/depends-on columns only carry information for a
  // structured (ordered) group: hide them entirely for a plain bag of
  // partitions rather than rendering a column of dashes.
  const showOrderingColumns = rows.some(
    (row) => !!row.fingerprint || (row.depends_on?.length ?? 0) > 0,
  );

  const retryPartition = useMutation({
    mutationFn: (index: number) => api.retryPartition(jobId, runId, taskId, index),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["partitions", jobId, runId, taskId] });
      queryClient.invalidateQueries({ queryKey: ["job", jobId, "runs", runId], exact: true });
      queryClient.invalidateQueries({ queryKey: ["job", jobId, "runs", runId, "receipt"] });
      queryClient.invalidateQueries({ queryKey: ["job", jobId, "runs", runId, "why"] });
      queryClient.invalidateQueries({ queryKey: ["job", jobId, "runs"], exact: true });
      queryClient.invalidateQueries({ queryKey: ["job", jobId], exact: true });
      queryClient.invalidateQueries({ queryKey: ["jobs"] });
      toast.success("Partition retry requested");
    },
    onError: (err: Error) => {
      toast.error(`Failed to retry partition: ${err.message}`);
    },
  });

  // eslint-disable-next-line react-hooks/incompatible-library -- TanStack Virtual's returned helpers (getVirtualItems/getTotalSize) are intentionally not memoized; this component re-renders on every scroll frame already
  const rowVirtualizer = useVirtualizer({
    count: rows.length,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => 30,
    overscan: 8,
    // Without a real layout pass (e.g. under jsdom, or before the first
    // ResizeObserver callback fires in the browser) the scroll element's
    // measured size is 0 and no rows would render at all. initialRect only
    // covers the first paint; the observer then reports clientHeight 0 and
    // clears the range. Keep the seed whenever the element has no layout.
    initialRect: { width: 640, height: 240 },
    observeElementRect: (instance, cb) => {
      const element = instance.scrollElement;
      if (!element) return;
      const targetWindow = instance.targetWindow;
      if (!targetWindow) return;
      const report = () => {
        cb({
          width: element.clientWidth || 640,
          height: element.clientHeight || 240,
        });
      };
      report();
      if (!targetWindow.ResizeObserver) return;
      const observer = new targetWindow.ResizeObserver(report);
      observer.observe(element);
      return () => observer.unobserve(element);
    },
  });

  const gridTemplateColumns = showOrderingColumns
    ? "1fr 88px 64px 76px 60px 96px 130px 116px"
    : "1fr 88px 64px 76px 60px 116px";

  return (
    <div className="mt-3" data-testid="partition-table">
      <div className="mb-1 flex items-center justify-between gap-2">
        <div
          data-testid="partition-table-total"
          className="text-[11px] font-bold lowercase text-muted-foreground"
        >
          Partitions ×{groupTotal}
          {statusFilter ? `, ${matchedTotal} ${statusFilter}` : null}
        </div>
        <select
          value={statusFilter}
          onChange={(e) => setStatusFilter(e.target.value)}
          data-testid="partition-status-filter"
          aria-label="Filter partitions by status"
          className="rounded border border-border/50 bg-card px-1.5 py-0.5 text-[11px] text-foreground focus:outline-hidden focus:ring-1 focus:ring-cyan/40"
        >
          <option value="">All statuses</option>
          {PARTITION_STATUS_OPTIONS.map((option) => (
            <option key={option} value={option}>
              {option}
            </option>
          ))}
        </select>
      </div>

      <div className="rounded border border-border/60">
        <div
          className="grid gap-0 border-b border-border/40 bg-muted/30 px-2 py-1 text-[11px] font-normal text-muted-foreground"
          style={{ gridTemplateColumns }}
        >
          <span>Value</span>
          <span>Status</span>
          <span>Attempt</span>
          <span>Duration</span>
          <span>Cache</span>
          {showOrderingColumns && <span>Fingerprint</span>}
          {showOrderingColumns && <span>Depends on</span>}
          <span className="text-right">Actions</span>
        </div>

        <div ref={scrollRef} className="max-h-48 overflow-auto">
          {isLoading ? (
            <div className="px-2 py-3 text-[11px] text-muted-foreground">Loading partitions…</div>
          ) : rows.length === 0 ? (
            <div className="px-2 py-3 text-[11px] text-muted-foreground">
              No partitions match this filter.
            </div>
          ) : (
            <div style={{ height: rowVirtualizer.getTotalSize(), position: "relative" }}>
              {rowVirtualizer.getVirtualItems().map((virtualRow) => {
                const row: PartitionInstance = rows[virtualRow.index];
                return (
                  <div
                    key={row.task_run_id}
                    data-testid="partition-row"
                    data-index={virtualRow.index}
                    className="grid items-center gap-0 border-b border-border/30 px-2 text-[11px]"
                    style={{
                      gridTemplateColumns,
                      position: "absolute",
                      top: 0,
                      left: 0,
                      width: "100%",
                      height: `${virtualRow.size}px`,
                      transform: `translateY(${virtualRow.start}px)`,
                    }}
                  >
                    <span className="truncate" title={row.value}>
                      {row.value}
                    </span>
                    <span>
                      <StatusBadge status={row.status} size="sm" />
                    </span>
                    <span className="">{row.attempt}</span>
                    <span className="truncate">{row.duration ?? "—"}</span>
                    <span>
                      {row.cache_hit ? (
                        <Archive className="h-3 w-3 text-cached" aria-label="cache hit" />
                      ) : (
                        <span className="text-muted-foreground">—</span>
                      )}
                    </span>
                    {showOrderingColumns && (
                      <span className="truncate" title={row.fingerprint}>
                        {row.fingerprint ? <IdChip value={row.fingerprint} label="fingerprint" /> : "—"}
                      </span>
                    )}
                    {showOrderingColumns && (
                      <span className="truncate" title={(row.depends_on ?? []).join(", ")}>
                        {(row.depends_on ?? []).join(", ") || "—"}
                      </span>
                    )}
                    <span className="flex items-center justify-end gap-1">
                      {onShowLogs && (
                        <Button
                          size="sm"
                          variant="ghost"
                          className="h-6 px-1.5 text-[11px]"
                          data-testid="partition-logs-button"
                          aria-label={`View logs for partition ${row.value || row.index}`}
                          onClick={() => onShowLogs(row)}
                        >
                          Logs
                        </Button>
                      )}
                      {row.status === "failed" && (
                        <Button
                          size="sm"
                          variant="outline"
                          className="h-6 px-1.5 text-[11px]"
                          data-testid="partition-retry-button"
                          disabled={retryPartition.isPending || !mayRetry}
                          title={mayRetry ? undefined : requiresRoleReason("runner", jobNamespace)}
                          onClick={() => retryPartition.mutate(row.index)}
                        >
                          Retry
                        </Button>
                      )}
                    </span>
                  </div>
                );
              })}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}

/* ── Small helpers ── */

function StatusDot({ status }: { status: string }) { return <StatusGlyph meta={statusMeta(status)} />; }

function TabButton({
  active,
  onClick,
  label,
}: {
  active: boolean;
  onClick: () => void;
  icon?: ReactNode;
  label: string;
}) {
  return (
    <button
      onClick={onClick}
      className={cn(
        "flex items-center gap-1.5 px-3 py-2 text-xs font-normal lowercase transition-colors",
        "border-b-2 -mb-px",
        active
          ? "border-primary text-foreground"
          : "border-transparent text-muted-foreground hover:text-foreground",
      )}
    >
      {label}
    </button>
  );
}

function MetadataCell({
  label,
  value,
  mono = false,
  idChip,
}: {
  label: string;
  value: string;
  mono?: boolean;
  idChip?: boolean;
}) {
  return (
    <div>
      <div className="mb-0.5 text-[11px] font-normal lowercase text-muted-foreground">
        {label}
      </div>
      <div
        className={cn(
          "text-xs text-foreground",
          mono && "",
        )}
      >
        <MetadataValue value={value} label={label} idChip={idChip} />
      </div>
    </div>
  );
}

function formatAttempts(runTask?: TaskRun): string {
  if (!runTask?.attempt && !runTask?.max_attempts) return "1 / 1";
  return `${runTask.attempt ?? 1} / ${runTask.max_attempts ?? 1}`;
}

function formatRetryAfter(value: string): string {
  return formatUTCTimestamp(value, value);
}

function getInitialPanelWidth() {
  const storedWidth =
    typeof window === "undefined"
      ? null
      : window.localStorage.getItem(taskPanelWidthStorageKey);
  const parsedWidth = storedWidth ? Number.parseInt(storedWidth, 10) : taskPanelDefaultWidth;
  const safeWidth = Number.isFinite(parsedWidth) ? parsedWidth : taskPanelDefaultWidth;
  return clampPanelWidth(safeWidth, typeof window === "undefined" ? undefined : window.innerWidth);
}

function clampPanelWidth(width: number, viewportWidth = 1280) {
  const maxWidth = Math.min(taskPanelMaxWidth, Math.floor(viewportWidth * 0.9));
  const minWidth = Math.min(taskPanelMinWidth, maxWidth);
  return Math.min(maxWidth, Math.max(minWidth, Math.round(width)));
}

function persistPanelWidth(width: number) {
  if (typeof window === "undefined") {
    return;
  }

  window.localStorage.setItem(taskPanelWidthStorageKey, String(width));
}

function appendTransition(existing: string, addition: string) {
  return existing ? `${existing}, ${addition}` : addition;
}
