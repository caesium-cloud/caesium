import { createRootRoute, createRoute, createRouter, redirect } from "@tanstack/react-router";
import { AppShell } from "./components/layout/AppShell";
import { ConsoleNotFound } from "./components/not-found-state";
import { AtomsPage } from "./features/atoms/AtomsPage";
import { ContractGraphPage } from "./features/contracts/ContractGraphPage";
import { DatabaseConsolePage } from "./features/database/DatabaseConsolePage";
import { DatasetHoldsPage } from "./features/datasets/DatasetHoldsPage";
import { DatasetsPage } from "./features/datasets/DatasetsPage";
import { IncidentDetailPage } from "./features/incidents/IncidentDetailPage";
import { IncidentsPage } from "./features/incidents/IncidentsPage";
import { LogConsolePage } from "./features/logs/LogConsolePage";
import { JobDefsPage } from "./features/jobdefs/JobDefsPage";
import { BlameRoutePage } from "./features/jobs/BlameView";
import { JobsPage } from "./features/jobs/JobsPage";
import { JobDetailPage } from "./features/jobs/JobDetailPage";
import { LineageRoutePage } from "./features/jobs/LineageGraph";
import { RunDetailPage } from "./features/jobs/RunDetailPage";
import { RunDiffRoutePage } from "./features/jobs/RunDiffView";
import { StatsPage } from "./features/stats/StatsPage";
import { SystemPage } from "./features/system/SystemPage";
import { AccessPage } from "./features/access/AccessPage";
import { TriggersPage } from "./features/triggers/TriggersPage";
import { api } from "./lib/api";
import { normalizeStatusFilter } from "./features/datasets/freshness-utils";
import { ConnectionsPage } from "./features/connectors/ConnectionsPage";
import { ExecutionDetailPage } from "./features/connectors/ExecutionDetailPage";
import { canReadConnectors } from "./features/auth/access";
import { getPrincipal } from "./lib/auth";
import type { ConnectorPageQuery, ConnectorSearch } from "./features/connectors/types";

const rootRoute = createRootRoute({
  component: AppShell,
  notFoundComponent: ConsoleNotFound,
});

const indexRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/",
  loader: () => { throw redirect({ to: '/jobs' }) },
});

async function requireConnectorsEnabled() {
  if (!canReadConnectors(getPrincipal()) || !(await api.getSystemFeatures()).connectors_enabled) throw redirect({ to: "/jobs" });
}

function connectorPageSearch(search: Record<string, unknown>): ConnectorPageQuery {
  const size = Number(search.page_size);
  return {
    cursor: typeof search.cursor === "string" ? search.cursor : undefined,
    page_size: [1, 5, 10, 25, 50, 100].includes(size) ? size : undefined,
  };
}

const connectionsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "connectors",
  validateSearch: (search: Record<string, unknown>): ConnectorSearch => ({
    ...connectorPageSearch(search),
    connection: typeof search.connection === "string" ? search.connection : undefined,
    workflow_type: typeof search.workflow_type === "string" ? search.workflow_type : undefined,
  }),
  loader: requireConnectorsEnabled,
  component: ConnectionsPage,
});

const externalExecutionRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "connectors/$connectionId/executions/$executionId",
  validateSearch: connectorPageSearch,
  loader: requireConnectorsEnabled,
  component: ExecutionDetailPage,
});

const jobsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs",
  component: JobsPage,
});

const jobDetailRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs/$jobId",
  component: JobDetailPage,
});

const jobRunsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs/$jobId/runs",
  component: JobDetailPage,
});

const jobTasksRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs/$jobId/tasks",
  component: JobDetailPage,
});

const jobConfigRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs/$jobId/config",
  component: JobDetailPage,
});

const jobYamlRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs/$jobId/yaml",
  component: JobDetailPage,
});

const jobBackfillsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs/$jobId/backfills",
  component: JobDetailPage,
});

const jobCacheRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs/$jobId/cache",
  component: JobDetailPage,
});

const blameRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs/$jobId/blame",
  validateSearch: (search: Record<string, unknown>) => ({
    from: typeof search.from === "string" ? search.from : undefined,
    to: typeof search.to === "string" ? search.to : undefined,
    task: typeof search.task === "string" ? search.task : undefined,
  }),
  component: BlameRoutePage,
});

const runDetailRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs/$jobId/runs/$runId",
  validateSearch: (search: Record<string, unknown>): { task?: string } =>
    typeof search.task === "string" && /^[0-9a-f-]{36}$/i.test(search.task) ? { task: search.task } : {},
  component: function RunWithSelection() {
    const { task } = runDetailRoute.useSearch();
    const { runId } = runDetailRoute.useParams();
    return <RunDetailPage key={`${runId}/${task ?? ""}`} initialTaskId={task} />;
  },
});

const runDiffRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobs/$jobId/runs/$runId/diff",
  validateSearch: (search: Record<string, unknown>) => ({
    to: typeof search.to === "string" ? search.to : undefined,
  }),
  component: RunDiffRoutePage,
});

const lineageRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "lineage",
  validateSearch: (search: Record<string, unknown>) => ({
    namespace: typeof search.namespace === "string" ? search.namespace : undefined,
    name: typeof search.name === "string" ? search.name : undefined,
  }),
  component: LineageRoutePage,
});

const contractsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "contracts",
  validateSearch: (search: Record<string, unknown>) => ({
    dataset: typeof search.dataset === "string" ? search.dataset : undefined,
  }),
  component: ContractGraphPage,
});

async function requireFreshnessEnabled() {
  const features = await api.getSystemFeatures();
  if (!features.freshness_enabled) {
    throw redirect({ to: "/jobs" });
  }
}

const datasetHoldsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "datasets/holds",
  validateSearch: (search: Record<string, unknown>): { namespace?: string; name?: string; hold?: string } => ({
    namespace: typeof search.namespace === "string" ? search.namespace : undefined,
    name: typeof search.name === "string" ? search.name : undefined,
    hold: typeof search.hold === "string" ? search.hold : undefined,
  }),
  loader: async () => {
    if (!(await api.getSystemFeatures()).data_assertions_enabled) throw redirect({ to: "/jobs" });
  },
  component: DatasetHoldsPage,
});

const datasetsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "datasets",
  validateSearch: (search: Record<string, unknown>) => {
    const status = normalizeStatusFilter(search.status);
    return {
      status: status === "all" ? undefined : status,
      namespace: typeof search.namespace === "string" ? search.namespace : undefined,
      name: typeof search.name === "string" ? search.name : undefined,
    };
  },
  loader: requireFreshnessEnabled,
  component: DatasetsPage,
});

async function requireAgentRemediationEnabled() {
  const features = await api.getSystemFeatures();
  if (!features.agent_remediation_enabled) {
    throw redirect({ to: "/jobs" });
  }
}

const incidentsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "incidents",
  validateSearch: (search: Record<string, unknown>) => {
    const out: {
      status?: string;
      class?: string;
      job_id?: string;
      needs_approval?: boolean;
    } = {};
    if (typeof search.status === "string") out.status = search.status;
    if (typeof search.class === "string") out.class = search.class;
    if (typeof search.job_id === "string") out.job_id = search.job_id;
    // The backend only supports a truthy needs_approval filter (awaiting-approval);
    // a falsy value is not a distinct server-side filter, so normalize it away
    // rather than persisting a URL that claims a filter the page never applies.
    if (search.needs_approval === true || search.needs_approval === "true") {
      out.needs_approval = true;
    }
    return out;
  },
  loader: requireAgentRemediationEnabled,
  component: IncidentsPage,
});

const incidentDetailRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "incidents/$incidentId",
  loader: requireAgentRemediationEnabled,
  component: IncidentDetailPage,
});

const statsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "stats",
  component: StatsPage,
});

const triggersRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "triggers",
  component: TriggersPage,
});

const atomsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "atoms",
  component: AtomsPage,
});

const databaseLegacyRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "database",
  loader: () => { throw redirect({ to: "/system/database" }) },
});

const databaseRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "system/database",
  component: DatabaseConsolePage,
});

const logsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "system/logs",
  component: LogConsolePage,
});

const systemRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "system",
  component: SystemPage,
});

const accessRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "access",
  component: AccessPage,
});

const jobDefsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "jobdefs",
  component: JobDefsPage,
});

const routeTree = rootRoute.addChildren([
  indexRoute,
  connectionsRoute,
  externalExecutionRoute,
  jobsRoute,
  jobDetailRoute,
  jobRunsRoute,
  jobTasksRoute,
  jobConfigRoute,
  jobYamlRoute,
  jobBackfillsRoute,
  jobCacheRoute,
  blameRoute,
  runDiffRoute,
  runDetailRoute,
  lineageRoute,
  contractsRoute,
  datasetsRoute,
  datasetHoldsRoute,
  incidentsRoute,
  incidentDetailRoute,
  statsRoute,
  triggersRoute,
  atomsRoute,
  systemRoute,
  logsRoute,
  databaseLegacyRoute,
  databaseRoute,
  jobDefsRoute,
  accessRoute,
]);

export const router = createRouter({ routeTree, scrollRestoration: true, scrollToTopSelectors: ["#main-content"] });

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
