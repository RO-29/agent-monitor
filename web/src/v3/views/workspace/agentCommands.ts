import { agentKey } from "../../components/AgentIcon";

/** Built-in slash commands the terminal agents accept; Insert puts "/name " in the box. */
// Only commands that run without a full-screen dialog: a dialog cannot be driven from a phone.
export const CLAUDE_COMMANDS: [string, string][] = [
  ["model", "Switch the model"], ["compact", "Compact the conversation"], ["clear", "Clear the conversation"], ["context", "Show context use"],
  ["cost", "Show the session cost"], ["usage", "Show plan usage"], ["review", "Review a pull request"],
  ["init", "Write a CLAUDE.md for this repo"], ["todos", "Show the todo list"], ["exit", "Exit the session"],
];
export const CODEX_COMMANDS: [string, string][] = [
  ["model", "Switch the model"], ["compact", "Compact the conversation"], ["new", "Start a new chat"], ["diff", "Show the git diff"],
  ["init", "Write an AGENTS.md"], ["exit", "Exit the session"],
];
// Each name is a command of cursor-agent 2026.12.04 (its slash menu); /model, /resume and /rewind open a picker in the terminal.
export const CURSOR_COMMANDS: [string, string][] = [
  ["model", "Select the model"], ["plan", "Plan mode"], ["ask", "Ask mode (read-only Q&A)"], ["summarize", "Summarize to reduce context"],
  ["context", "Show context use"], ["clear", "Start a new chat"], ["resume", "Resume a recent chat"], ["fork", "Fork the chat"],
  ["rewind", "Jump back to an earlier message"], ["mcp", "Manage MCP servers"], ["changes", "Review the changes"], ["jobs", "Show active tasks"],
  ["usage", "Show plan usage"], ["auto-review", "Toggle Auto-review"], ["run-everything", "Toggle Run Everything"], ["sandbox", "Sandbox settings"],
  ["max-mode", "Toggle Max mode"], ["fast", "Toggle Fast mode"],
];
export const OPENCODE_COMMANDS: [string, string][] = [
  ["model", "Switch the model"], ["compact", "Summarize and compact the session"], ["new", "Start a new session"], ["undo", "Revert the last message"],
  ["redo", "Restore a reverted message"], ["models", "List available models"], ["agents", "Switch agent mode"],
  ["diff", "Show session file changes"], ["init", "Create AGENTS.md for this repo"], ["share", "Share the session"], ["help", "Show available commands"],
];
export const PI_COMMANDS: [string, string][] = [
  ["compact", "Compact session context"], ["tree", "Show session tree"], ["fork", "Fork from an earlier message"],
  ["model", "Switch provider and model"], ["thinking", "Set thinking effort level"], ["new", "Start a new session"],
  ["resume", "Switch to another session"], ["settings", "Show Pi settings"], ["clear", "Clear the conversation"],
];
export const agentCommands = (agent: string) => {
  const k = agentKey(agent);
  if (k === "codex") return CODEX_COMMANDS;
  if (k === "claude") return CLAUDE_COMMANDS;
  if (k === "cursor") return CURSOR_COMMANDS;
  if (k === "opencode") return OPENCODE_COMMANDS;
  if (k === "pi") return PI_COMMANDS;
  return [];
};
