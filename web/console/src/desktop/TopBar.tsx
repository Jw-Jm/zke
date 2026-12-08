import type { Ref } from "react";
import {
  CircleDot,
  LayoutPanelLeft,
  LogOut,
  Menu,
  Moon,
  Settings,
  Sun,
  Tag,
  UserRound,
} from "lucide-react";

import type { StreamState } from "@/api/events";
import { useSessionContext } from "@/auth/session-context";
import { StatusDot } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { HintTooltip } from "@/components/ui/tooltip";
import { cn } from "@/lib/cn";
import { formatRelative } from "@/lib/time";
import { ScopeSelector } from "@/scope/ScopeSelector";
import { useScopeStore } from "@/scope/scope-store";
import { useThemeStore } from "@/theme/theme-store";

const STREAM_LABELS: Record<
  StreamState,
  { label: string; tone: "success" | "warning" | "neutral" }
> = {
  open: { label: "实时同步", tone: "success" },
  connecting: { label: "连接中", tone: "warning" },
  reconnecting: { label: "重连中", tone: "warning" },
  closed: { label: "未连接", tone: "neutral" },
};

/**
 * The global bar sits above every module for the whole session.
 *
 * It carries the two pieces of context that outlive a module — which Project is
 * being worked in, and whether the Cluster stream is live — plus the two
 * preferences that belong to the person rather than to a page. The old
 * wordmark, repository link and window controls are gone: the shell no longer
 * has floating windows to manage here.
 */
export function TopBar({
  streamState,
  lastEventAt,
  menuOpen,
  menuButtonRef,
  onOpenMenu,
  onOpenApp,
  onResetWorkspace,
  className,
}: {
  streamState: StreamState;
  lastEventAt: Date | null;
  menuOpen: boolean;
  menuButtonRef?: Ref<HTMLButtonElement>;
  onOpenMenu: () => void;
  onOpenApp: (appId: string) => void;
  onResetWorkspace: () => void;
  className?: string;
}) {
  const { session, logout, logoutPending } = useSessionContext();
  const scope = useScopeStore((state) => state.scope);
  const setScope = useScopeStore((state) => state.setScope);
  const theme = useThemeStore((state) => state.theme);
  const toggleTheme = useThemeStore((state) => state.toggleTheme);

  const stream = STREAM_LABELS[streamState];

  return (
    <header
      className={cn(
        "border-border bg-surface flex h-14 shrink-0 items-center gap-2 border-b px-3",
        className,
      )}
    >
      <Button
        ref={menuButtonRef}
        variant="ghost"
        size="icon-sm"
        className="min-[600px]:hidden"
        onClick={onOpenMenu}
        aria-label="打开功能菜单"
        aria-haspopup="dialog"
        aria-expanded={menuOpen}
      >
        <Menu />
      </Button>

      <ScopeSelector scope={scope} onChange={setScope} />

      <div className="flex min-w-0 flex-1 items-center justify-end gap-1">
        <HintTooltip
          label={
            lastEventAt
              ? `集群状态事件流：${stream.label}，最近事件 ${formatRelative(lastEventAt)}`
              : `集群状态事件流：${stream.label}`
          }
        >
          <span className="text-muted-foreground mr-1 hidden items-center gap-1.5 text-[11px] sm:inline-flex">
            <StatusDot tone={stream.tone} />
            {stream.label}
          </span>
        </HintTooltip>

        <Button
          size="icon-sm"
          variant="ghost"
          onClick={toggleTheme}
          aria-label={theme === "dark" ? "切换到浅色主题" : "切换到深色主题"}
        >
          {theme === "dark" ? <Sun /> : <Moon />}
        </Button>

        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="sm" className="gap-1.5 px-2 text-xs">
              <UserRound className="text-subtle-foreground" />
              <span className="max-w-32 truncate">{session?.user.display_name ?? "未登录"}</span>
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" className="w-56">
            <DropdownMenuLabel>
              <span className="text-foreground block text-[13px] font-medium">
                {session?.user.display_name}
              </span>
              <span className="zke-mono text-subtle-foreground block text-xs">
                {session?.user.username}
              </span>
            </DropdownMenuLabel>
            <DropdownMenuSeparator />
            <DropdownMenuItem onSelect={() => onOpenApp("settings")}>
              <Settings />
              系统设置与改密
            </DropdownMenuItem>
            <DropdownMenuItem onSelect={onResetWorkspace}>
              <LayoutPanelLeft />
              重置工作区偏好
            </DropdownMenuItem>
            <DropdownMenuItem disabled>
              <CircleDot />
              会话到期：{session ? formatRelative(session.expires_at) : "—"}
            </DropdownMenuItem>
            <DropdownMenuItem disabled className="items-start">
              <Tag className="mt-0.5" />
              <span className="grid min-w-0 gap-0.5">
                Server 版本
                <span className="zke-mono text-subtle-foreground text-[11px] break-all">
                  {session?.server_version || "—"}
                </span>
              </span>
            </DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem
              variant="danger"
              disabled={logoutPending}
              onSelect={() => {
                void logout();
              }}
            >
              <LogOut />
              退出登录
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    </header>
  );
}
