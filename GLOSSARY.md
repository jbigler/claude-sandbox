# ccs

Runs Claude Code in containers: one-off runs limited to one project folder, and managers that run all the time.

## Language

**Access**:
The domains and host ports that the sandbox of a folder can reach.
_Avoid_: Permissions, allowlist, network rules

**Manager**:
A named, always-on Claude with its own instructions, projects and schedule.
_Avoid_: Orchestrator, bot, assistant

**Gate**:
The part of a manager that holds its network connection, enforces its access and sends its notifications.
_Avoid_: Proxy, sidecar

**Worker**:
An agent that a manager hands a task to.
_Avoid_: Subagent, builder

**Task**:
A piece of work that a manager does.
_Avoid_: Ticket, to-do

**Job**:
Something a manager runs on a schedule.
_Avoid_: Cron, scheduled task

**Run**:
One time that a job ran, with its result and its log.
_Avoid_: Execution

**Activity**:
Something you do yourself, which a manager tracks for you.
_Avoid_: Task, to-do, reminder

**To-do**:
An activity in a calendar that has no start, and perhaps a day by which it is due.
_Avoid_: Task

**Project**:
For a manager, a repository it may work in. For a one-off run, the current folder.
_Avoid_: Workspace
