import React from "react";
import { SafeMarkdown as SharedSafeMarkdown } from "@/components/SafeMarkdown";
import { cn } from "@/lib/utils";

interface NodeSafeMarkdownProps {
  content: string;
  className?: string;
}

export const SafeMarkdown: React.FC<NodeSafeMarkdownProps> = ({
  content,
  className,
}) => (
  <SharedSafeMarkdown
    content={content}
    className={className}
    highlightWarnings
    size="xs"
    emptyFallback={
      <div className={cn("text-xs text-muted-foreground", className)}>
        暂无内容。点击「快速插入模板」或直接输入该节点的服务清单、日志路径与运维禁忌。
      </div>
    }
  />
);
