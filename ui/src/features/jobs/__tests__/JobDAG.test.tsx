import { act, fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { JobDAG } from "../JobDAG";
import { ReactFlow } from "@xyflow/react";
import type { Atom, JobDAGResponse, TaskRun } from "@/lib/api";

const { flowDimensions, fitView } = vi.hoisted(() => ({
  flowDimensions: { width: 960, height: 600 },
  fitView: vi.fn(),
}));

vi.mock("@xyflow/react", () => {
  const ReactFlow = ({
    nodes = [],
    edges = [],
    onNodeClick,
    fitViewOptions,
    maxZoom,
    proOptions,
    children,
  }: {
    nodes?: Array<Record<string, unknown>>;
    edges?: Array<Record<string, unknown>>;
    onNodeClick?: (event: React.MouseEvent, node: Record<string, unknown>) => void;
    fitViewOptions?: Record<string, unknown>;
    maxZoom?: number;
    proOptions?: { hideAttribution?: boolean };
    children?: React.ReactNode;
  }) => (
    <div
      data-testid="reactflow-mock"
      data-fit-view-padding={String(fitViewOptions?.padding ?? "")}
      data-fit-view-max-zoom={String(fitViewOptions?.maxZoom ?? "")}
      data-max-zoom={String(maxZoom ?? "")}
    >
      {nodes.map((node) => {
        const id = String(node.id);
        const data = (node.data ?? {}) as Record<string, unknown>;
        const edgeDegree = (data.edgeDegree ?? {}) as Record<string, unknown>;
        return (
          <button
            key={id}
            type="button"
            data-testid={`node-${id}`}
            data-node-type={String(node.type)}
            data-status={String(data.status ?? "")}
            data-selected={String(Boolean(data.isSelected))}
            data-edge-incoming={String(edgeDegree.incoming ?? "")}
            data-edge-outgoing={String(edgeDegree.outgoing ?? "")}
            data-edge-total={String(edgeDegree.total ?? "")}
            onClick={(event) => onNodeClick?.(event, node)}
          >
            {String(data.label ?? id)}
          </button>
        );
      })}
      {edges.map((edge) => {
        const source = String(edge.source);
        const target = String(edge.target);
        const data = (edge.data ?? {}) as Record<string, unknown>;
        const style = (edge.style ?? {}) as Record<string, unknown>;
        return (
          <button
            key={String(edge.id)}
            type="button"
            data-testid={`edge-${source}-${target}`}
            data-output-count={String(data.outputCount ?? "")}
            data-contract-defined={String(Boolean(data.contractDefined))}
            data-animated={String(Boolean(edge.animated))}
            data-stroke={String(style.stroke ?? "")}
            data-dasharray={String(style.strokeDasharray ?? "")}
            onClick={() => (data.onOpenDetails as (() => void) | undefined)?.()}
          />
        );
      })}
      {proOptions?.hideAttribution ? null : (
        <div className="react-flow__attribution">React Flow</div>
      )}
      {children}
    </div>
  );

  return {
    __esModule: true,
    ReactFlow: vi.fn(ReactFlow),
    Background: () => null,
    Controls: () => null,
    useNodesInitialized: () => true,
    useReactFlow: () => ({ fitView, getNodes: () => [], viewportInitialized: true }),
    useStore: (selector: (state: typeof flowDimensions) => unknown) => selector(flowDimensions),
    MarkerType: { ArrowClosed: "arrow-closed" },
    Position: { Left: "left", Right: "right", Top: "top", Bottom: "bottom" },
  };
});

vi.mock("dagre", () => {
  class Graph {
    private nodes = new Map<string, { x: number; y: number }>();

    setDefaultEdgeLabel() {}
    setGraph() {}
    setNode(id: string) {
      this.nodes.set(id, { x: 0, y: 0 });
    }
    setEdge() {}
    node(id: string) {
      return this.nodes.get(id) ?? { x: 0, y: 0 };
    }
  }

  return {
    __esModule: true,
    default: {
      graphlib: { Graph },
      layout: () => undefined,
    },
  };
});

const atoms: Record<string, Atom> = {
  "atom-1": {
    id: "atom-1",
    engine: "docker",
    image: "busybox:1.38.0",
    command: "echo one",
    spec: {},
    created_at: "2026-03-24T00:00:00Z",
    updated_at: "2026-03-24T00:00:00Z",
  },
  "atom-2": {
    id: "atom-2",
    engine: "docker",
    image: "busybox:1.38.0",
    command: "echo two",
    spec: {},
    created_at: "2026-03-24T00:00:00Z",
    updated_at: "2026-03-24T00:00:00Z",
  },
};

describe("JobDAG", () => {
  it("retains measured sizes across selection without fixing the node dimensions", () => {
    const dag: JobDAGResponse = {
      job_id: "job-1",
      nodes: [{ id: "task-1", atom_id: "atom-1" }],
      edges: [],
    };
    const view = render(<JobDAG dag={dag} atoms={atoms} />);
    const flow = vi.mocked(ReactFlow);
    const dimensions = { width: 260, height: 112 };
    act(() => flow.mock.lastCall?.[0].onNodesChange?.([{ type: "dimensions", id: "task-1", dimensions }]));
    view.rerender(<JobDAG dag={dag} atoms={atoms} selectedTaskId="task-1" />);
    const node = flow.mock.lastCall?.[0].nodes?.[0];
    expect(node?.data.isSelected).toBe(true);
    expect(node?.measured).toEqual(dimensions);
    expect(node).not.toHaveProperty("width");
    expect(node).not.toHaveProperty("height");
  });

  it("refits after React Flow observes a settled canvas resize", () => {
    let nextFrame = 0;
    const frames = new Map<number, FrameRequestCallback>();
    const requestFrame = vi.spyOn(window, "requestAnimationFrame").mockImplementation((callback) => {
      const frame = ++nextFrame;
      frames.set(frame, callback);
      return frame;
    });
    const cancelFrame = vi.spyOn(window, "cancelAnimationFrame").mockImplementation((frame) => {
      frames.delete(frame);
    });
    fitView.mockClear();
    flowDimensions.width = 960;
    flowDimensions.height = 600;

    const dag: JobDAGResponse = {
      job_id: "job-1",
      nodes: [
        { id: "task-1", atom_id: "atom-1" },
        { id: "task-2", atom_id: "atom-2" },
      ],
      edges: [{ from: "task-1", to: "task-2" }],
    };
    const view = render(<JobDAG dag={dag} atoms={atoms} />);

    try {
      const staleFrame = nextFrame;
      flowDimensions.height = 400;
      view.rerender(<JobDAG dag={dag} atoms={atoms} />);

      expect(cancelFrame).toHaveBeenCalledWith(staleFrame);
      expect(frames.has(staleFrame)).toBe(false);
      expect(fitView).not.toHaveBeenCalled();

      const currentFrame = nextFrame;
      frames.get(currentFrame)?.(0);
      expect(fitView).toHaveBeenCalledTimes(1);
      expect(fitView).toHaveBeenCalledWith(expect.objectContaining({ padding: 0.2, minZoom: 0.05 }));
    } finally {
      view.unmount();
      requestFrame.mockRestore();
      cancelFrame.mockRestore();
    }
  });

  it("maps branch nodes and normalizes completed task status", () => {
    const dag: JobDAGResponse = {
      job_id: "job-1",
      nodes: [
        { id: "task-1", atom_id: "atom-1", output_schema: { type: "object" } },
        { id: "branch-1", atom_id: "atom-2", type: "branch" },
      ],
      edges: [],
    };

    render(
      <JobDAG
        dag={dag}
        atoms={atoms}
        taskStatus={{ "task-1": "completed", "branch-1": "running" }}
        selectedTaskId="task-1"
      />,
    );

    expect(screen.getByTestId("node-task-1")).toHaveAttribute("data-node-type", "task");
    expect(screen.getByTestId("node-task-1")).toHaveAttribute("data-status", "succeeded");
    expect(screen.getByTestId("node-task-1")).toHaveAttribute("data-selected", "true");
    expect(screen.getByTestId("node-branch-1")).toHaveAttribute("data-node-type", "branch");
    expect(screen.getByTestId("node-branch-1")).toHaveAttribute("data-status", "running");
  });

  it("forwards node clicks to the consumer", () => {
    const onNodeClick = vi.fn();
    const dag: JobDAGResponse = {
      job_id: "job-1",
      nodes: [{ id: "task-1", atom_id: "atom-1" }],
      edges: [],
    };

    render(<JobDAG dag={dag} atoms={atoms} onNodeClick={onNodeClick} />);

    fireEvent.click(screen.getByTestId("node-task-1"));
    expect(onNodeClick).toHaveBeenCalledWith("task-1");
  });

  it("labels nodes with the resolved task name", () => {
    const dag: JobDAGResponse = {
      job_id: "job-1",
      nodes: [{ id: "task-1", atom_id: "atom-1" }],
      edges: [],
    };

    render(
      <JobDAG
        dag={dag}
        atoms={atoms}
        taskDefinitions={{
          "task-1": {
            id: "task-1",
            job_id: "job-1",
            atom_id: "atom-1",
            name: "extract",
            node_selector: {},
            retries: 0,
            retry_delay: 0,
            retry_backoff: false,
            trigger_rule: "all_success",
            created_at: "",
            updated_at: "",
          },
        }}
      />,
    );

    expect(screen.getByTestId("node-task-1")).toHaveTextContent("extract");
  });

  it("tightens single-node DAGs and passes zero edge degree", () => {
    const dag: JobDAGResponse = {
      job_id: "job-1",
      nodes: [{ id: "task-1", atom_id: "atom-1" }],
      edges: [],
    };

    render(<JobDAG dag={dag} atoms={atoms} />);

    expect(screen.getByTestId("reactflow-mock")).toHaveAttribute("data-fit-view-padding", "0.06");
    expect(screen.getByTestId("reactflow-mock")).toHaveAttribute("data-fit-view-max-zoom", "2.2");
    expect(screen.getByTestId("reactflow-mock")).toHaveAttribute("data-max-zoom", "2.2");
    expect(screen.getByTestId("node-task-1")).toHaveAttribute("data-edge-incoming", "0");
    expect(screen.getByTestId("node-task-1")).toHaveAttribute("data-edge-outgoing", "0");
    expect(screen.getByTestId("node-task-1")).toHaveAttribute("data-edge-total", "0");
  });

  it("marks output-bearing contract edges and skipped branch paths", () => {
    const dag: JobDAGResponse = {
      job_id: "job-1",
      nodes: [
        { id: "task-1", atom_id: "atom-1" },
        { id: "task-2", atom_id: "atom-2" },
      ],
      edges: [{ from: "task-1", to: "task-2", contract_defined: true }],
    };

    const taskRunData: Record<string, TaskRun> = {
      "task-1": {
        id: "run-task-1",
        job_run_id: "run-1",
        task_id: "task-1",
        atom_id: "atom-1",
        engine: "docker",
        image: "busybox:1.38.0",
        command: ["echo", "one"],
        status: "succeeded",
        output: { rows: "10", status: "ok" },
        created_at: "2026-03-24T00:00:00Z",
        updated_at: "2026-03-24T00:00:00Z",
      },
    };

    render(
      <JobDAG
        dag={dag}
        atoms={atoms}
        taskMetadata={{
          "task-1": { status: "succeeded" },
          "task-2": { status: "skipped" },
        }}
        taskRunData={taskRunData}
      />,
    );

    expect(screen.getByTestId("edge-task-1-task-2")).toHaveAttribute("data-output-count", "2");
    expect(screen.getByTestId("node-task-1")).toHaveAttribute("data-edge-incoming", "0");
    expect(screen.getByTestId("node-task-1")).toHaveAttribute("data-edge-outgoing", "1");
    expect(screen.getByTestId("node-task-2")).toHaveAttribute("data-edge-incoming", "1");
    expect(screen.getByTestId("node-task-2")).toHaveAttribute("data-edge-outgoing", "0");
    expect(screen.getByTestId("edge-task-1-task-2")).toHaveAttribute("data-contract-defined", "true");
    expect(screen.getByTestId("edge-task-1-task-2")).toHaveAttribute("data-stroke", "hsl(var(--text-4))");
    expect(screen.getByTestId("edge-task-1-task-2")).toHaveAttribute("data-dasharray", "2 5");
    expect(screen.getByTestId("edge-task-1-task-2")).toHaveAttribute("data-animated", "false");
  });

  it("opens edge details with run outputs and contract information", () => {
    const dag: JobDAGResponse = {
      job_id: "job-1",
      nodes: [
        { id: "task-1", atom_id: "atom-1", output_schema: { type: "object", properties: { rows: { type: "integer" } } } },
        { id: "task-2", atom_id: "atom-2" },
      ],
      edges: [{ from: "task-1", to: "task-2", contract_defined: true }],
    };

    const taskRunData: Record<string, TaskRun> = {
      "task-1": {
        id: "run-task-1",
        job_run_id: "run-1",
        task_id: "task-1",
        atom_id: "atom-1",
        engine: "docker",
        image: "busybox:1.38.0",
        command: ["echo", "one"],
        status: "succeeded",
        output: { rows: "10" },
        created_at: "2026-03-24T00:00:00Z",
        updated_at: "2026-03-24T00:00:00Z",
      },
    };

    render(
      <JobDAG
        dag={dag}
        atoms={atoms}
        taskRunData={taskRunData}
        taskDefinitions={{
          "task-1": {
            id: "task-1",
            job_id: "job-1",
            atom_id: "atom-1",
            name: "extract",
            node_selector: {},
            retries: 0,
            retry_delay: 0,
            retry_backoff: false,
            trigger_rule: "all_success",
            output_schema: { type: "object", properties: { rows: { type: "integer" } } },
            created_at: "",
            updated_at: "",
          },
          "task-2": {
            id: "task-2",
            job_id: "job-1",
            atom_id: "atom-2",
            name: "transform",
            node_selector: {},
            retries: 0,
            retry_delay: 0,
            retry_backoff: false,
            trigger_rule: "all_success",
            input_schema: { extract: { type: "object", properties: { rows: { type: "integer" } }, required: ["rows"] } },
            created_at: "",
            updated_at: "",
          },
        }}
      />,
    );

    fireEvent.click(screen.getByTestId("edge-task-1-task-2"));

    expect(screen.getByText("extract → transform")).toBeInTheDocument();
    expect(screen.getByText("Observed outputs for this run")).toBeInTheDocument();
    expect(screen.getByText("rows:")).toBeInTheDocument();
    expect(screen.getByText("10")).toBeInTheDocument();
    expect(screen.getByTitle("Consumer requirements declared")).toBeInTheDocument();
  });
});
