/** Built-in slash commands the terminal agents accept; Insert puts "/name " in the box. */
// Only commands that run without a full-screen dialog: a dialog cannot be driven from a phone.
export const CLAUDE_COMMANDS: [string, string][] = [
  ["compact", "Compact the conversation"], ["clear", "Clear the conversation"], ["context", "Show context use"],
  ["cost", "Show the session cost"], ["usage", "Show plan usage"], ["review", "Review a pull request"],
  ["init", "Write a CLAUDE.md for this repo"], ["todos", "Show the todo list"], ["exit", "Exit the session"],
];
export const CODEX_COMMANDS: [string, string][] = [
  ["compact", "Compact the conversation"], ["new", "Start a new chat"], ["diff", "Show the git diff"],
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
export const agentCommands = (agent: string) => (agent === "codex" ? CODEX_COMMANDS : agent === "claude" ? CLAUDE_COMMANDS : agent === "cursor" ? CURSOR_COMMANDS : []);
