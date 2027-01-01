# ccs

Runs Claude Code in a container that is limited to one project folder.

## Language

**Access**:
The domains and host ports that the sandbox of a folder can reach.
_Avoid_: Permissions, allowlist, network rules

**Manager**:
A named, always-on assistant with its own instructions, projects and schedule.
_Avoid_: Orchestrator, bot, assistant

**Worker**:
An agent that a manager hands a task to.
_Avoid_: Subagent, builder

**Task**:
A piece of work that a manager does.
_Avoid_: Ticket, to-do

**Job**:
Something a manager runs on a schedule.
_Avoid_: Cron, scheduled task

**Activity**:
Something you do yourself, which a manager tracks for you.
_Avoid_: Task, to-do, reminder

**Project**:
For a manager, a repository it may work in. For a one-off run, the current folder.
_Avoid_: Workspace
