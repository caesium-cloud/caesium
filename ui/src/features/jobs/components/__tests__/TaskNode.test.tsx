import { render, screen, within } from '@testing-library/react';
import { describe, it, expect } from 'vitest';
import { ReactFlowProvider } from '@xyflow/react';
import { TaskNode, type TaskFlowNode } from '../TaskNode';
import type { NodeProps } from '@xyflow/react';

function renderTaskNode(data: TaskFlowNode['data']) {
  const props = {
    id: 'test-node',
    data,
    type: 'task',
    selected: false,
    zIndex: 0,
    isConnectable: true,
    positionAbsoluteX: 0,
    positionAbsoluteY: 0,
    draggable: true,
    selectable: true,
    deletable: true,
    dragging: false,
  } satisfies NodeProps<TaskFlowNode>;

  return render(
    <ReactFlowProvider>
      <TaskNode {...props} />
    </ReactFlowProvider>
  );
}

describe('TaskNode', () => {
  it.each([
    ['[1,2]', '[1,2]'],
    ['123', '123'],
    ['["printf","hello world","again"]', 'printf "hello world" again'],
  ])('preserves command %s faithfully', (command, expected) => {
    renderTaskNode({ label: 'command', status: 'succeeded', command });
    expect(screen.getByText(expected)).toBeInTheDocument();
  });
  it('renders task with succeeded status', () => {
    renderTaskNode({
      label: 'task-abc123',
      status: 'succeeded',
      atom: { image: 'alpine:3.25', engine: 'docker', command: ['echo', 'hello'] },
      engine: 'docker',
      command: ['echo', 'hello'],
    });
    expect(screen.getByTestId('status-icon-succeeded')).toBeInTheDocument();
  });

  it('renders the full task name as the primary truncated line', () => {
    const taskName = 'bootstrap-operator-live-state-collector';

    renderTaskNode({
      label: taskName,
      status: 'pending',
      atom: { image: 'alpine:3.25', engine: 'docker', command: [] },
      engine: 'docker',
      command: [],
    });

    const primaryLabel = screen.getByTestId('task-node-label');
    expect(primaryLabel).toHaveTextContent(taskName);
    expect(primaryLabel).toHaveAttribute('title', taskName);
    expect(primaryLabel).toHaveClass('truncate');
    expect(screen.queryByText('bootstra')).not.toBeInTheDocument();

    const imageLabel = screen.getByTestId('task-node-image');
    expect(imageLabel).toHaveTextContent('alpine:3.25');
    expect(imageLabel).toHaveClass('truncate');
  });

  it('renders task with failed status and shows error info', () => {
    renderTaskNode({
      label: 'task-def456',
      status: 'failed',
      atom: { image: 'node:18', engine: 'docker', command: ['npm', 'test'] },
      engine: 'docker',
      command: ['npm', 'test'],
      error: 'exit code 1',
    });
    expect(screen.getByText('exit code 1')).toBeInTheDocument();
    expect(screen.getByText('exit code 1')).toHaveClass('text-danger');
  });

  it('renders task with cached status', () => {
    renderTaskNode({
      label: 'task-cache',
      status: 'cached',
      atom: { image: 'alpine:3.25', engine: 'docker', command: ['echo', 'cache'] },
      engine: 'docker',
      command: ['echo', 'cache'],
    });

    expect(screen.getByTestId('status-icon-cached')).toBeInTheDocument();
    expect(screen.getByText('Successful output restored from cache. No container started.')).toBeInTheDocument();
  });

  it('renders docker engine icon', () => {
    renderTaskNode({
      label: 'task-ghi789',
      status: 'pending',
      atom: { image: 'alpine:3.25', engine: 'docker', command: [] },
      engine: 'docker',
      command: [],
    });
    expect(screen.getByTestId('engine-icon-docker')).toBeInTheDocument();
  });

  it('renders command arguments', () => {
    renderTaskNode({
      label: 'task-jkl012',
      status: 'pending',
      atom: { image: 'python:3', engine: 'docker', command: ['python', '-m', 'pytest'] },
      engine: 'docker',
      command: ['python', '-m', 'pytest'],
    });
    expect(screen.getByText('python -m pytest')).toBeInTheDocument();
  });

  it('renders image name', () => {
    renderTaskNode({
      label: 'task-mno345',
      status: 'pending',
      atom: { image: 'registry.example.com/myorg/myimage:v2', engine: 'docker', command: [] },
      engine: 'docker',
      command: [],
    });
    expect(screen.getByText('myimage:v2')).toBeInTheDocument();
  });

  it('renders shell commands from serialized command strings', () => {
    renderTaskNode({
      label: 'task-shell',
      status: 'running',
      atom: { image: 'alpine:3.25', engine: 'docker', command: '["sh","-c","echo streamed logs"]' },
      engine: 'docker',
      command: '["sh","-c","echo streamed logs"]',
    });

    expect(screen.getByText('shell')).toBeInTheDocument();
    expect(screen.getByText('"echo streamed logs"')).toBeInTheDocument();
  });

  it('does not render redundant schema or in/out badges on the node chrome', () => {
    renderTaskNode({
      label: 'task-contract',
      status: 'succeeded',
      atom: { image: 'alpine:3.25', engine: 'docker', command: ['echo', 'contract'] },
      engine: 'docker',
      command: ['echo', 'contract'],
    });

    expect(screen.queryByText('IN')).not.toBeInTheDocument();
    expect(screen.queryByText('OUT')).not.toBeInTheDocument();
  });

  it('hides dangling handles on nodes with no incident edges', () => {
    renderTaskNode({
      label: 'single-task',
      status: 'pending',
      atom: { image: 'alpine:3.25', engine: 'docker', command: [] },
      engine: 'docker',
      command: [],
      edgeDegree: { incoming: 0, outgoing: 0, total: 0 },
    });

    expect(screen.queryByTestId('task-node-target-handle')).not.toBeInTheDocument();
    expect(screen.queryByTestId('task-node-source-handle')).not.toBeInTheDocument();
  });

  it('renders runtime badges for resolved volumes and Kubernetes identity', () => {
    renderTaskNode({
      label: 'task-runtime',
      status: 'pending',
      atom: {
        image: 'alpine:3.25',
        engine: 'kubernetes',
        command: ['echo', 'runtime'],
        spec: {
          resolvedVolumeMounts: [
            { type: 'pvc', source: 'shared-work', target: '/work' },
            { type: 'pvc', source: 'shared-cache', target: '/cache' },
          ],
          kubernetes: {
            serviceAccountName: 'caesium-writer',
          },
        },
      },
      engine: 'kubernetes',
      command: ['echo', 'runtime'],
    });

    expect(screen.getByTestId('runtime-volume-badge')).toHaveTextContent('2');
    expect(screen.getByTestId('runtime-identity-badge')).toHaveTextContent('SA');
    expect(screen.getByTitle('ServiceAccount caesium-writer')).toBeInTheDocument();
  });

  it('renders the fan-out badge and stacked-card affordance for a fanned task with no status breakdown', () => {
    renderTaskNode({
      label: 'process-file',
      status: 'running',
      atom: { image: 'alpine:3.25', engine: 'docker', command: ['echo', 'partition'] },
      engine: 'docker',
      command: ['echo', 'partition'],
      partitionCount: 3,
    });

    expect(screen.getByTestId('fanout-badge')).toHaveTextContent('×3');
    expect(screen.getAllByTestId('fanout-stack-card')).toHaveLength(2);
    // No `partition_status_counts` was supplied, so only the badge renders.
    expect(screen.queryByTestId('fanout-status-strip')).not.toBeInTheDocument();
  });

  it('does not render fan-out chrome for an unfanned task', () => {
    renderTaskNode({
      label: 'single-run',
      status: 'succeeded',
      atom: { image: 'alpine:3.25', engine: 'docker', command: [] },
      engine: 'docker',
      command: [],
      partitionCount: 1,
    });

    expect(screen.queryByTestId('fanout-badge')).not.toBeInTheDocument();
    expect(screen.queryByTestId('fanout-stack-card')).not.toBeInTheDocument();
    expect(screen.queryByTestId('fanout-status-strip')).not.toBeInTheDocument();
  });

  it('renders fan-out chrome for a single-partition group carrying partition identity', () => {
    // Regression: an expansion that materializes exactly one instance still has
    // a partition value (and its own cache identity/log) — gating on
    // `partitionCount > 1` alone silently hid the badge for it, so the same
    // step's node changed shape run to run as N crossed 1.
    renderTaskNode({
      label: 'process-file',
      status: 'succeeded',
      atom: { image: 'alpine:3.25', engine: 'docker', command: ['echo', 'partition'] },
      engine: 'docker',
      command: ['echo', 'partition'],
      partitionCount: 1,
      partitionValue: 'alpha',
    });

    expect(screen.getByTestId('fanout-badge')).toHaveTextContent('×1');
    expect(screen.getAllByTestId('fanout-stack-card')).toHaveLength(2);
  });

  it('renders a fan-out status strip proportional to partition_status_counts', () => {
    renderTaskNode({
      label: 'process-file',
      status: 'running',
      atom: { image: 'alpine:3.25', engine: 'docker', command: ['echo', 'partition'] },
      engine: 'docker',
      command: ['echo', 'partition'],
      partitionCount: 4,
      partitionStatusCounts: { succeeded: 2, failed: 1, running: 1 },
    });

    const strip = screen.getByTestId('fanout-status-strip');
    const segments = within(strip).getAllByTestId('fanout-status-segment');
    // Canonical order is succeeded, cached, failed, skipped, running, pending —
    // only statuses present in the map render, in that order.
    expect(segments.map((segment) => segment.getAttribute('data-status'))).toEqual([
      'succeeded',
      'failed',
      'running',
    ]);
    expect(segments[0]).toHaveStyle({ width: '50%' });
    expect(segments[1]).toHaveStyle({ width: '25%' });
    expect(segments[2]).toHaveStyle({ width: '25%' });
  });
});
