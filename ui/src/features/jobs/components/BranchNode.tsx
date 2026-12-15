import { memo } from "react";
import type { NodeProps } from "@xyflow/react";
import { TaskNode, type TaskFlowNode } from "./TaskNode";

export const BranchNode = memo((props: NodeProps<TaskFlowNode>) => <TaskNode {...props} data={{ ...props.data, taskType: "branch" }} />);
BranchNode.displayName = "BranchNode";
