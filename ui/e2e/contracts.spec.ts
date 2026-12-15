import { expect, test, type APIRequestContext, type APIResponse, type Page } from "@playwright/test";
import { stringify } from "yaml";
import { applyDefinitions, findJobByAlias, type FixtureDefinition } from "./helpers/fixtures";

type ContractFixtureDefinition = Omit<FixtureDefinition, "trigger"> & {
  apiVersion: string;
  kind: string;
  trigger: {
    type: string;
    configuration: Record<string, unknown>;
  };
  steps: Array<{
    name: string;
    engine: string;
    image: string;
    command: string[];
    outputSchema?: Record<string, unknown>;
  }>;
};

type ContractGraphResponse = {
  nodes: Array<{
    id: string;
    kind: string;
    alias?: string;
  }>;
  edges: ContractGraphEdge[];
};

type ContractGraphEdge = {
  id: string;
  from: string;
  to: string;
  class: string;
  verdict?: string;
};

const shellImage = "alpine:3.25";

test("operator can inspect the feature-gated contract graph", async ({ page, request }) => {
  const suffix = Date.now().toString(36);
  const producerAlias = `contract-ui-producer-${suffix}`;
  const consumerAlias = `contract-ui-consumer-${suffix}`;

  await applyDefinitions(
    request,
    buildProducerDefinition(producerAlias),
    buildConsumerDefinition(consumerAlias, producerAlias),
  );
  const producer = await findJobByAlias(request, producerAlias);
  const consumer = await findJobByAlias(request, consumerAlias);
  const edge = await waitForContractEdge(request, producerAlias, consumerAlias);

  await page.goto("/contracts");

  await expect(page.locator("aside").getByRole("link", { name: /^Contracts\b/ })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Contracts", exact: true })).toBeVisible();
  await expect(page.getByTestId(`contract-node:job:${producerAlias}`)).toContainText(producerAlias);
  await expect(page.getByTestId(`contract-node:job:${producerAlias}`)).toHaveAttribute("href", `/jobs/${producer.id}`);
  await expect(page.getByTestId(`contract-node:job:${consumerAlias}`)).toContainText(consumerAlias);
  await expect(page.getByTestId(`contract-node:job:${consumerAlias}`)).toHaveAttribute("href", `/jobs/${consumer.id}`);

  const edgeLabel = page.getByTestId(contractEdgeTestId(edge));
  await expect(edgeLabel).toBeVisible();
  await expect(edgeLabel).toHaveAttribute("data-edge-class", "inferred");
  await expect(edgeLabel).toHaveAttribute("data-edge-verdict", "compatible");
});

test("operator can acknowledge a breaking contract finding from the JobDefs diff", async ({ page, request }, testInfo) => {
  const suffix = Date.now().toString(36);
  const producerAlias = `contract-diff-producer-${suffix}`;
  const consumerAlias = `contract-diff-consumer-${suffix}`;

  await applyDefinitions(
    request,
    buildProducerDefinition(producerAlias),
    buildConsumerDefinition(consumerAlias, producerAlias),
  );
  await waitForContractEdge(request, producerAlias, consumerAlias);

  await page.goto("/jobdefs");
  const editedProducerYaml = stringify(buildProducerDefinition(producerAlias, []));
  await replaceJobDefsEditorContents(page, editedProducerYaml);
  await expect(page.getByText("1 step")).toBeVisible();
  const diffResponsePromise = page.waitForResponse(
    (response) => response.url().includes("/v1/jobdefs/diff") && response.request().method() === "POST",
  );
  await page.getByRole("tab", { name: /Diff vs server/i }).click();
  const diffResponse = await diffResponsePromise;
  const diffResponseBody = await diffResponseBodyForDiagnostics(diffResponse);
  await testInfo.attach("jobdefs-diff-response.json", {
    body: diffResponseBody,
    contentType: "application/json",
  });

  const breakingBadge = page.getByTestId("contract-finding-badge").filter({ hasText: "breaking" }).first();
  try {
    await expect(breakingBadge).toBeVisible();
  } catch (error) {
    throw new Error(
      [
        "expected JobDefs diff to render a breaking contract finding badge",
        `POST /v1/jobdefs/diff returned ${diffResponse.status()} ${diffResponse.statusText()}`,
        truncateForDiagnostics(diffResponseBody),
        error instanceof Error ? error.message : String(error),
      ].join("\n\n"),
      { cause: error },
    );
  }
  await expect(breakingBadge).toContainText(`${producerAlias}.output.row_count`);
  await expect(breakingBadge).toContainText(`consumer: ${consumerAlias}`);

  const applyButton = page.getByRole("button", { name: /Apply definition/i });
  await expect(applyButton).toBeDisabled();

  await page.getByLabel("Breaking change acknowledgement reason").fill("accepted during contract migration");
  await expect(applyButton).toBeEnabled();
  await applyButton.click();
  await expect(page.getByText(/Applied successfully/)).toBeVisible();
});

function buildProducerDefinition(alias: string, outputKeys = ["row_count"]): ContractFixtureDefinition {
  return {
    apiVersion: "v1",
    kind: "Job",
    metadata: {
      alias,
    },
    trigger: {
      type: "cron",
      configuration: {
        cron: "0 2 * * *",
        timezone: "UTC",
      },
    },
    steps: [
      {
        name: "export",
        engine: "docker",
        image: shellImage,
        outputSchema: outputSchemaForKeys(outputKeys),
        command: ["sh", "-c", "echo export"],
      },
    ],
  };
}

function outputSchemaForKeys(keys: string[]) {
  return {
    type: "object",
    required: keys,
    properties: Object.fromEntries(keys.map((key) => [key, { type: "integer" }])),
  };
}

function buildConsumerDefinition(alias: string, producerAlias: string): ContractFixtureDefinition {
  return {
    apiVersion: "v1",
    kind: "Job",
    metadata: {
      alias,
    },
    trigger: {
      type: "event",
      configuration: {
        events: [
          {
            type: "run_completed",
            source: "caesium",
            filter: {
              job_alias: producerAlias,
            },
          },
        ],
        paramMapping: {
          upstream_rows: "$.tasks[0].output.row_count",
        },
      },
    },
    steps: [
      {
        name: "load",
        engine: "docker",
        image: shellImage,
        command: ["sh", "-c", "echo load"],
      },
    ],
  };
}

async function waitForContractEdge(
  request: APIRequestContext,
  producerAlias: string,
  consumerAlias: string,
): Promise<ContractGraphEdge> {
  let latest: ContractGraphResponse | undefined;
  const expected = `job:${producerAlias}|job:${consumerAlias}|inferred|compatible`;

  await expect
    .poll(
      async () => {
        const response = await request.get("/v1/contracts/graph");
        if (!response.ok()) {
          return "";
        }
        latest = (await response.json()) as ContractGraphResponse;
        return latest.edges
          .map((edge) => `${edge.from}|${edge.to}|${edge.class}|${edge.verdict ?? ""}`)
          .join("\n");
      },
      {
        timeout: 15_000,
        intervals: [500, 1_000, 2_000],
      },
    )
    .toContain(expected);

  const edge = latest?.edges.find(
    (candidate) =>
      candidate.from === `job:${producerAlias}` &&
      candidate.to === `job:${consumerAlias}` &&
      candidate.class === "inferred" &&
      candidate.verdict === "compatible",
  );
  if (!edge) {
    throw new Error(`contract graph did not return edge ${expected}`);
  }
  return edge;
}

function contractEdgeTestId(edge: ContractGraphEdge): string {
  return `contract-edge:${edge.class}:${edge.id}`;
}

async function diffResponseBodyForDiagnostics(response: APIResponse): Promise<string> {
  const body = await response.text();
  try {
    return JSON.stringify(JSON.parse(body), null, 2);
  } catch {
    return body;
  }
}

async function replaceJobDefsEditorContents(page: Page, contents: string) {
  const editor = page.locator(".cm-content[contenteditable='true']");
  await expect(editor).toBeVisible();

  const expected = normalizeJobDefsEditorText(contents);
  await expect(async () => {
    await editor.click();
    await page.keyboard.press("ControlOrMeta+A");
    await page.keyboard.insertText(contents);
    expect(normalizeJobDefsEditorText(await editor.innerText())).toBe(expected);
  }).toPass();
}

function normalizeJobDefsEditorText(value: string): string {
  return value.replace(/\r\n/g, "\n").replace(/\u00a0/g, " ").trimEnd();
}

function truncateForDiagnostics(value: string, limit = 12_000): string {
  if (value.length <= limit) {
    return value;
  }
  const omitted = value.length - limit;
  return `${value.slice(0, limit)}\n... truncated ${omitted} characters`;
}
