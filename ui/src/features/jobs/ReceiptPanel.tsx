import { MetadataValue } from "@/components/ui/metadata-value";
import { ImageReference } from "@/components/ui/image-reference";
import { IdChip } from "@/components/ui/id-chip";
import { type ChangeEvent, useState } from "react";
import { useMutation, useQuery } from "@tanstack/react-query";
import { Loader2, ShieldCheck } from "lucide-react";
import { toast } from "sonner";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { api, type Receipt, type ReceiptDrift, type ReceiptDriftKind, type ReceiptTaskEntry, type VerifyResult } from "@/lib/api";
import { cn } from "@/lib/utils";

interface ReceiptPanelProps {
  jobId: string;
  runId: string;
}

const RECEIPT_INFO_BADGE_CLASS =
  "border-border/60 bg-muted/40 text-text-3 shadow-none hover:bg-muted/50";
const RECEIPT_INFO_PANEL_CLASS =
  "rounded-md border border-border/60 bg-muted/25 p-3 text-xs text-text-3";

export function ReceiptPanel({ jobId, runId }: ReceiptPanelProps) {
  const [committedReceiptText, setCommittedReceiptText] = useState("");
  const [inputError, setInputError] = useState<string | null>(null);

  const receiptQuery = useQuery({
    queryKey: ["job", jobId, "runs", runId, "receipt"],
    queryFn: () => api.getReceipt(jobId, runId),
    enabled: Boolean(jobId && runId),
    staleTime: 15_000,
  });

  const verifyMutation = useMutation({
    mutationFn: (receipt: Receipt) => api.postVerify(receipt),
    onSuccess: (result) => {
      toast.success(result.match ? "Committed receipt is reproducible" : "Committed receipt drift detected");
    },
    onError: (err: Error) => toast.error(`Receipt verify failed: ${err.message}`),
  });

  const degradedTasks = receiptQuery.data?.degraded_tasks ?? [];

  const handleVerify = () => {
    const parsed = parseCommittedReceipt(committedReceiptText, jobId, runId);
    if ("error" in parsed) {
      setInputError(parsed.error);
      return;
    }

    setInputError(null);
    verifyMutation.mutate(parsed.receipt);
  };

  const handleUpload = async (event: ChangeEvent<HTMLInputElement>) => {
    const file = event.target.files?.[0];
    if (!file) {
      return;
    }

    try {
      setInputError(null);
      setCommittedReceiptText(await file.text());
    } catch (err) {
      const message = err instanceof Error ? err.message : "Could not read receipt file";
      setInputError(message);
    } finally {
      event.target.value = "";
    }
  };

  const handleCommittedReceiptChange = (value: string) => {
    setCommittedReceiptText(value);
    if (inputError) {
      setInputError(null);
    }
  };

  return (
    <Card data-testid="receipt-panel">
      <CardHeader className="pb-3">
        <div className="flex flex-col gap-3 md:flex-row md:items-start md:justify-between">
          <div>
            <CardTitle className="flex items-center gap-2 text-sm">

              Reproducibility Receipt
            </CardTitle>
            <p className="mt-1 max-w-3xl text-xs text-text-3">
              Verify checks a committed receipt you provide against this run&apos;s persisted task rows. Image and command drift are reported only when those rows differ from the receipt; re-applying the job definition does not change them. It is not a self-check of the receipt displayed here.
            </p>
          </div>
          {receiptQuery.data ? <ReceiptStatus receipt={receiptQuery.data} /> : null}
        </div>
      </CardHeader>
      <CardContent className="space-y-5">
        {receiptQuery.isLoading ? (
          <ReceiptSkeleton />
        ) : receiptQuery.error ? (
          <div
            data-testid="receipt-error"
            className="rounded-md border border-warning/25 bg-warning/10 p-3 text-xs text-warning"
          >
            <div className="flex items-start gap-2">
              <span aria-hidden="true" className="cs-status-glyph cs-status-paused text-gold" />
              <div>
                <div className="font-bold">Receipt unavailable</div>
                <div className="mt-1 text-warning">{receiptQuery.error.message}</div>
              </div>
            </div>
          </div>
        ) : receiptQuery.data ? (
          <>
            <ReceiptContent receipt={receiptQuery.data} />
            {receiptQuery.data.degraded ? <UnverifiableSummary tasks={degradedTasks} /> : null}
          </>
        ) : (
          <div className="text-xs text-text-3">No receipt returned for this run.</div>
        )}

        <VerifyForm
          committedReceiptText={committedReceiptText}
          inputError={inputError}
          isPending={verifyMutation.isPending}
          result={verifyMutation.data}
          onChange={handleCommittedReceiptChange}
          onUpload={handleUpload}
          onVerify={handleVerify}
        />
      </CardContent>
    </Card>
  );
}

function ReceiptSkeleton() {
  return (
    <div className="space-y-3" data-testid="receipt-loading">
      <Skeleton className="h-10 w-full" />
      <Skeleton className="h-24 w-full" />
      <Skeleton className="h-28 w-full" />
    </div>
  );
}

function ReceiptStatus({ receipt }: { receipt: Receipt }) {
  return receipt.degraded === true ? (
    <Badge
      data-testid="receipt-degraded-status"
      variant="secondary"
      className={cn("h-fit gap-1.5", RECEIPT_INFO_BADGE_CLASS)}
    >

      degraded-unverifiable
    </Badge>
  ) : (
    <Badge data-testid="receipt-degraded-status" variant="success" className="h-fit gap-1.5">
      <ShieldCheck className="h-3.5 w-3.5" />
      reproducible
    </Badge>
  );
}

function ReceiptContent({ receipt }: { receipt: Receipt }) {
  const tasks = receipt.tasks ?? [];

  return (
    <div data-testid="receipt-summary" className="space-y-4">
      <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-4">
        <MetadataCell testId="receipt-version" label="receipt_version" value={`v${receipt.receipt_version}`} mono />
        <MetadataCell testId="receipt-run-id" label="run_id" idChip value={receipt.run_id} mono />
        <MetadataCell testId="receipt-job-id" label="job_id" idChip value={receipt.job_id} mono />
        <MetadataCell testId="receipt-job-alias" label="job_alias" value={receipt.job_alias ?? ""} mono />
        <MetadataCell testId="receipt-git-commit" label="git_commit" idChip value={receipt.git_commit ?? ""} mono />
        <MetadataCell
          testId="receipt-manifest-content-hash"
          label="manifest_content_hash" idChip
          value={receipt.manifest_content_hash ?? ""}
          mono
        />
        <MetadataCell testId="receipt-task-count" label="tasks" value={String(tasks.length)} mono />
        <MetadataCell testId="receipt-degraded" label="degraded" value={String(receipt.degraded ?? false)} mono />
      </div>

      <div className="rounded-md border border-border/60 bg-background/40 p-3">
        <div className="text-[11px] font-bold lowercase text-muted-foreground">
          receipt_digest
        </div>
        <div
          data-testid="receipt-digest"
          className="mt-1 break-all text-xs text-text-1"
          title={receipt.receipt_digest}
        >
          <IdChip value={receipt.receipt_digest} label="receipt digest" />
        </div>
      </div>

      <div className="space-y-2">
        <SectionLabel>tasks</SectionLabel>
        <div className="space-y-2">
          {tasks.map((task) => (
            <div
              key={`${task.task_name}:${task.identity_hash}`}
              data-testid="receipt-task-row"
              data-task-name={task.task_name}
              className="rounded-md border border-border/50 bg-background/40 p-3"
            >
              <div className="flex flex-col gap-2 md:flex-row md:items-start md:justify-between">
                <div className="min-w-0">
                  <div
                    data-testid="receipt-task-name"
                    className="break-words text-sm font-bold text-text-1"
                  >
                    {task.task_name}
                  </div>
                  <div className="mt-1 break-all text-xs text-text-3" data-testid="receipt-task-image">
                    <ImageReference image={task.image} />
                  </div>
                </div>
                <div className="flex flex-wrap gap-2">
                  <Badge
                    data-testid="receipt-task-digest-pinned-marker"
                    variant={task.digest_pinned ? "success" : "secondary"}
                    className={cn("text-[11px]", task.digest_pinned ? undefined : RECEIPT_INFO_BADGE_CLASS)}
                  >
                    digest_pinned={String(task.digest_pinned)}
                  </Badge>
                  {task.degraded === true ? (
                    <Badge
                      data-testid="receipt-task-unverifiable-marker"
                      variant="secondary"
                      className={cn("text-[11px]", RECEIPT_INFO_BADGE_CLASS)}
                    >
                      unverifiable
                    </Badge>
                  ) : null}
                </div>
              </div>

              <div className="mt-3 grid gap-3 md:grid-cols-2">
                <MetadataCell
                  testId="receipt-task-identity-hash"
                  label="identity_hash" idChip
                  value={task.identity_hash ?? ""}
                  mono
                />
                <MetadataCell
                  testId="receipt-task-resolved-image-digest"
                  label="resolved_image_digest" idChip
                  value={task.resolved_image_digest ?? ""}
                  mono
                />
                {task.command ? (
                  <MetadataCell
                    testId="receipt-task-command"
                    label="command"
                    value={task.command}
                    mono
                  />
                ) : null}
                <MetadataCell
                  testId="receipt-task-digest-pinned"
                  label="digest_pinned"
                  value={String(task.digest_pinned)}
                  mono
                />
                <MetadataCell
                  testId="receipt-task-degraded"
                  label="degraded"
                  value={String(task.degraded ?? false)}
                  mono
                />
              </div>

              {task.degraded_reason ? (
                <div
                  data-testid="receipt-task-degraded-reason"
                  className="mt-3 rounded-md border border-border/60 bg-muted/25 p-2 text-xs text-text-3"
                >
                  {task.degraded_reason}
                </div>
              ) : null}
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}

function UnverifiableSummary({ tasks }: { tasks: string[] }) {
  if (tasks.length === 0) {
    return null;
  }

  return (
    <div
      data-testid="receipt-unverifiable-summary"
      className={RECEIPT_INFO_PANEL_CLASS}
    >
      <div className="flex items-start gap-2">

        <div>
          <div className="font-bold">This receipt is degraded-unverifiable.</div>
          <div className="mt-1 text-text-3">
            Unverifiable tasks:{" "}
            {tasks.map((task, index) => (
              <span key={`${task}:${index}`}>
                {index > 0 ? ", " : null}
                <span data-testid="receipt-degraded-task" className="">
                  {task}
                </span>
              </span>
            ))}
          </div>
        </div>
      </div>
    </div>
  );
}

interface VerifyFormProps {
  committedReceiptText: string;
  inputError: string | null;
  isPending: boolean;
  result?: VerifyResult;
  onChange: (value: string) => void;
  onUpload: (event: ChangeEvent<HTMLInputElement>) => void;
  onVerify: () => void;
}

function VerifyForm({
  committedReceiptText,
  inputError,
  isPending,
  result,
  onChange,
  onUpload,
  onVerify,
}: VerifyFormProps) {
  return (
    <div className="space-y-3 rounded-md border border-border/60 bg-muted/25 p-3" data-testid="receipt-verify-form">
      <div className="flex flex-col gap-3 md:flex-row md:items-center md:justify-between">
        <div>
          <SectionLabel>verify committed receipt</SectionLabel>
          <p className="mt-1 text-xs text-text-3">
            Paste or upload the receipt JSON committed with this run.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <input
            id="receipt-file-upload"
            data-testid="receipt-verify-upload"
            type="file"
            accept=".receipt,.json,application/json"
            className="sr-only"
            onChange={onUpload}
          />
          <Button asChild variant="outline" size="sm">
            <label htmlFor="receipt-file-upload" className="cursor-pointer">

              Upload .receipt
            </label>
          </Button>
          <Button
            type="button"
            size="sm"
            onClick={onVerify}
            disabled={isPending || committedReceiptText.trim().length === 0}
            data-testid="receipt-verify-submit"
          >
            {isPending ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <ShieldCheck className="h-3.5 w-3.5" />}
            Verify
          </Button>
        </div>
      </div>

      <textarea
        data-testid="receipt-verify-input"
        value={committedReceiptText}
        onChange={(event) => onChange(event.target.value)}
        spellCheck={false}
        className="min-h-[128px] w-full resize-y rounded-md border border-border/70 bg-background/60 p-3 text-xs text-text-1 outline-hidden focus:border-primary"
        placeholder='{"receipt_version":1,"run_id":"...","job_id":"...","tasks":[],"degraded":false,"receipt_digest":"..."}'
      />

      {inputError ? (
        <div
          data-testid="receipt-verify-input-error"
          className="rounded-md border border-danger/25 bg-danger/10 p-2 text-xs text-danger"
        >
          {inputError}
        </div>
      ) : null}

      {result ? <VerifyResultView result={result} /> : null}
    </div>
  );
}

function VerifyResultView({ result }: { result: VerifyResult }) {
  const verdict = verifyVerdict(result);
  const isDegraded = verdict === "degraded-unverifiable";
  const isDrift = !result.match && !isDegraded;
  const degradedTasks = result.degraded_tasks ?? [];
  const drifts = result.drifts ?? [];

  return (
    <div
      data-testid="receipt-verify-result"
      className={cn(
        "space-y-3 rounded-md border p-3",
        result.match
          ? "border-success/30 bg-success/10"
          : isDrift
            ? "border-danger/30 bg-danger/10"
            : "border-border/60 bg-muted/25",
      )}
    >
      <div className="flex flex-wrap items-center gap-2">
        <Badge
          data-testid="receipt-verify-verdict"
          variant={result.match ? "success" : isDrift ? "destructive" : "secondary"}
          className={isDegraded ? RECEIPT_INFO_BADGE_CLASS : undefined}
        >
          {verdict}
        </Badge>
        <span className="text-[11px] text-text-3">run_id={result.run_id}</span>
      </div>

      <div className="grid gap-3 md:grid-cols-2">
        <MetadataCell
          testId="receipt-verify-expected-digest"
          label="expected_digest" idChip
          value={result.expected_digest}
          mono
        />
        <MetadataCell
          testId="receipt-verify-actual-digest"
          label="actual_digest" idChip
          value={result.actual_digest}
          mono
        />
        <MetadataCell testId="receipt-verify-match" label="match" value={String(result.match)} mono />
        <MetadataCell testId="receipt-verify-degraded" label="degraded" value={String(result.degraded ?? false)} mono />
      </div>

      {degradedTasks.length > 0 ? (
        <div className="rounded-md border border-border/60 bg-muted/25 p-2 text-xs text-text-3">
          <span className="font-bold">degraded_tasks </span>
          {degradedTasks.map((task, index) => (
            <span key={`${task}:${index}`}>
              {index > 0 ? ", " : null}
              <span data-testid="receipt-verify-degraded-task" className="">
                {task}
              </span>
            </span>
          ))}
        </div>
      ) : null}

      {drifts.length > 0 ? (
        <div className="space-y-2">
          <SectionLabel>drifts</SectionLabel>
          {drifts.map((drift, index) => (
            <DriftRow key={`${drift.kind}:${drift.task ?? "run"}:${index}`} drift={drift} />
          ))}
        </div>
      ) : (
        <div data-testid="receipt-verify-no-drifts" className="text-xs text-text-3">
          No drift returned by the backend.
        </div>
      )}
    </div>
  );
}

function DriftRow({ drift }: { drift: ReceiptDrift }) {
  return (
    <div data-testid="receipt-verify-drift-row" className="rounded-md border border-border/50 bg-background/40 p-2">
      <div className="flex flex-wrap items-center gap-2">
        <Badge data-testid="receipt-verify-drift-kind" variant="outline" className="text-[11px]">
          {drift.kind}
        </Badge>
        {drift.task ? (
          <span data-testid="receipt-verify-drift-task" className="text-[11px] text-text-3">
            {drift.task}
          </span>
        ) : null}
      </div>
      <div data-testid="receipt-verify-drift-detail" className="mt-1 text-xs text-text-3">
        {drift.detail}
      </div>
      {drift.expected || drift.actual ? (
        <div className="mt-2 grid gap-2 md:grid-cols-2">
          <MetadataCell label="expected" value={drift.expected ?? ""} mono />
          <MetadataCell label="actual" value={drift.actual ?? ""} mono />
        </div>
      ) : null}
    </div>
  );
}

function MetadataCell({
  label,
  value,
  mono,
  idChip,
  testId,
}: {
  label: string;
  value: string;
  mono?: boolean;
  idChip?: boolean;
  testId?: string;
}) {
  return (
    <div className="min-w-0 rounded-md border border-border/50 bg-background/40 p-2">
      <div className="text-[11px] font-bold lowercase text-muted-foreground">
        {label}
      </div>
      <div
        data-testid={testId}
        className={cn("mt-1 break-all text-xs text-text-1", mono ? "" : undefined)}
        title={value}
      >
        <MetadataValue value={value} label={label} idChip={idChip} />
      </div>
    </div>
  );
}

function SectionLabel({ children }: { children: string }) {
  return (
    <div className="text-[11px] font-bold lowercase text-muted-foreground">
      {children}
    </div>
  );
}

function verifyVerdict(result: VerifyResult): "reproducible" | "degraded-unverifiable" | ReceiptDriftKind | "drift" {
  if (result.match) {
    return "reproducible";
  }
  if (result.degraded) {
    return "degraded-unverifiable";
  }

  const drifts = result.drifts ?? [];
  return drifts.find((drift) => drift.kind !== "receipt_digest_mismatch")?.kind ?? drifts[0]?.kind ?? "drift";
}

type ParseResult = { receipt: Receipt } | { error: string };

function parseCommittedReceipt(raw: string, currentJobId: string, currentRunId: string): ParseResult {
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch (err) {
    const detail = err instanceof Error ? err.message : "invalid JSON";
    return { error: `Committed receipt JSON could not be parsed: ${detail}` };
  }

  const receipt = normalizeReceipt(parsed);
  if (!receipt) {
    return { error: "Committed receipt JSON does not match the Receipt shape." };
  }

  if (receipt.job_id !== currentJobId || receipt.run_id !== currentRunId) {
    return { error: "Committed receipt job_id and run_id must match the current run." };
  }

  return { receipt };
}

function normalizeReceipt(value: unknown): Receipt | null {
  if (!isObject(value)) {
    return null;
  }

  const tasks = value.tasks ?? [];
  if (!Array.isArray(tasks)) {
    return null;
  }

  const normalizedTasks = tasks.map(normalizeReceiptTaskEntry);
  if (normalizedTasks.some((task) => task === null)) {
    return null;
  }

  const degradedTasks = value.degraded_tasks ?? undefined;
  if (degradedTasks !== undefined && !isStringArray(degradedTasks)) {
    return null;
  }

  if (
    typeof value.receipt_version !== "number" ||
    typeof value.run_id !== "string" ||
    typeof value.job_id !== "string" ||
    !isOptionalString(value.job_alias) ||
    !isOptionalString(value.git_commit) ||
    !isOptionalString(value.manifest_content_hash) ||
    !isOptionalBoolean(value.degraded) ||
    typeof value.receipt_digest !== "string"
  ) {
    return null;
  }

  return {
    receipt_version: value.receipt_version,
    run_id: value.run_id,
    job_id: value.job_id,
    job_alias: value.job_alias ?? undefined,
    git_commit: value.git_commit ?? undefined,
    manifest_content_hash: value.manifest_content_hash ?? undefined,
    tasks: normalizedTasks as ReceiptTaskEntry[],
    degraded: value.degraded ?? false,
    degraded_tasks: degradedTasks,
    receipt_digest: value.receipt_digest,
  };
}

function normalizeReceiptTaskEntry(value: unknown): ReceiptTaskEntry | null {
  if (!isObject(value)) {
    return null;
  }

  if (
    typeof value.task_name === "string" &&
    typeof value.identity_hash === "string" &&
    typeof value.image === "string" &&
    isOptionalString(value.command) &&
    isOptionalString(value.resolved_image_digest) &&
    typeof value.digest_pinned === "boolean" &&
    isOptionalBoolean(value.degraded) &&
    isOptionalString(value.degraded_reason)
  ) {
    return {
      task_name: value.task_name,
      identity_hash: value.identity_hash,
      image: value.image,
      command: value.command ?? undefined,
      resolved_image_digest: value.resolved_image_digest ?? undefined,
      digest_pinned: value.digest_pinned,
      degraded: value.degraded ?? false,
      degraded_reason: value.degraded_reason ?? undefined,
    };
  }

  return null;
}

function isOptionalString(value: unknown): value is string | null | undefined {
  return value === undefined || value === null || typeof value === "string";
}

function isOptionalBoolean(value: unknown): value is boolean | null | undefined {
  return value === undefined || value === null || typeof value === "boolean";
}

function isStringArray(value: unknown): value is string[] {
  return Array.isArray(value) && value.every((item) => typeof item === "string");
}

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
