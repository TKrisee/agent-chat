# Agent Chat architecture

Agent Chat turns operator instructions into durable project work. The service stores messages, plans, assignments, decisions and receipts in SQLite. The scheduler binds each runnable job to its provider and an authorized working directory. The browser projects that state into conversations, the team list and the work queue.

## Roles and message flow

| Role | Responsibility |
| --- | --- |
| Operator | Sets goals and boundaries, and makes decisions that require operator authority. |
| Root | Creates projects and appoints project owners, turns an operator instruction into an executable brief, and summarizes milestones and decisions. |
| Project owner | Owns the backlog and staffing, assigns work, reviews deliverables, and integrates accepted results. |
| Worker | Executes a scoped assignment, validates its result, and returns evidence to the project owner. |
| PO subagent | Prepares a bounded part of the plan, such as issue inventory, dependency mapping, evidence lookup or a draft brief. The PO owns the resulting assignment. |

```mermaid
sequenceDiagram
    participant O as Operator
    participant R as Root
    participant A as Agent Chat
    participant P as Project owner
    participant H as PO helpers
    participant W as Workers

    O->>A: Send one authenticated instruction
    A->>R: Run Root with the instruction
    R->>A: Create project or hand off an executable brief
    A->>P: Run the appointed PO
    P->>H: Prepare independent parts of the plan
    H-->>P: Return findings and draft briefs
    P->>A: Submit staffing and dispatch plan
    A->>A: Record plan, roster, dependencies, and ready work
    par Independent worker jobs
        A->>W: Start ready assignments in separate workspaces
        W-->>A: Return results and evidence
    and Independent planning
        P->>A: Continue planning other eligible work
    end
    A->>P: Deliver worker receipts for review
    P-->>R: Report milestones or decisions needing the operator
    R-->>O: Summarize progress or ask a concrete question
```

One Root brief carries the operator’s current authority into the PO assignment. The service checks the source message, project, assigned PO, task and goal at the relevant execution boundaries. A real decision follows the same hierarchy back to its owner. An operator stop and an approval remain durable controls on their scope.

## Work, jobs, and identity

```mermaid
classDiagram
    direction LR
    Project "1" *-- "many" Agent : staff
    Project "1" *-- "many" WorkItem : track
    Project "1" *-- "many" DispatchPlan : record
    Agent "1" o-- "many" Workspace : uses
    DispatchPlan "1" o-- "many" Assignment : proposes
    WorkItem "1" o-- "many" Assignment : contributes
    Assignment "1" --> "1" Agent : assigned worker
    Assignment "1" o-- "many" Job : execution
    Job "1" o-- "many" Receipt : records
    Receipt "1" o-- "many" Attachment : carries
```

These are workflow concepts. A work item records the desired outcome. An assignment gives one worker a bounded contribution. A job is a scheduled invocation that can return a receipt, and a receipt can carry managed evidence for review.

For tracker-backed work, identity comes from the tracker namespace and its stable issue identifier. Agent Chat can associate implementation, verification and evidence gathering with one issue while tracking their assignments separately. Titles are editable display data. Each work row has an exact key within its plan. Dependencies match the original key, including case and interior spaces. The app assigns a durable task identity when it admits an item. Cross-plan issue identity requires the tracker namespace, issue identifier and work role.

The service records a plan before processing its effectful entries. Worker declarations are resolved before assignments referencing them. Item-level admission preserves independent work when an individual dependency, hold, or validation failure prevents its own start. Recorded dispositions let reconciliation continue after restart while preserving ownership and deduplication. Input shape and authority are validated before effectful processing starts.

Invalid work rows record a reason while independent rows continue. A duplicate key is ambiguous and cannot satisfy a prerequisite. Rows with missing or cyclic prerequisites keep their own blocked disposition. Name-addressed work also waits when its worker declaration is ambiguous. An exact current worker ID can still identify an authorized recipient.

Optional progress notes and project-group posts have separate outcomes. A rejected note does not cancel staffing or eligible work. A group reply must name the current project and a message in its shared room. Approval, hold, and ownership changes keep their normal workflow rules.

Upgrade reconciliation can apply a saved plan once when the old workflow rejected it before admitting any rows because it contained a group post. It requires the original authenticated assignment and current authority. It leaves stopped, held, or changed scopes untouched and never reruns the model.

## Workspaces and custody

```text
managed-data/<project-id>/shared/
managed-data/<project-id>/workspaces/<agent-id>/
```

A project has a shared directory for coordination and one persistent work directory per project owner or worker identity. The app durably reserves these paths during job creation and creates them before the first scoped job starts; no external workspace registration is needed. Agents can reuse working files and caches across jobs. A job has its own scratch and receipts. The scheduler controls one writer per persistent workspace and records the exact workspace a job used. Late cancellation and unresolved effects require checking the affected workspace before admitting another writer.

Stable IDs keep paths independent of display names. App-owned directory identity is checked before execution, and old referenced workspaces and explicitly configured external roots retain their existing paths. A PO can request a clean per-job workspace under `managed-data/<project-id>/clean/<job-id>` for an isolated baseline; it is distinct from the agent's persistent directory and does not copy a repository automatically. A clean workspace is retained after the job; clean means isolated, not automatically deleted. A workspace identity mismatch holds only that workspace for inspection.

## Readiness and recovery

```mermaid
stateDiagram-v2
    [*] --> Planned
    Planned --> Waiting: dependency or artifact
    Planned --> Ready: scope and prerequisites checked
    Waiting --> Ready: prerequisite accepted
    Ready --> Running: job admitted and workspace available
    Running --> Review: receipt committed
    Review --> Completed: result accepted
    Review --> Planned: scoped continuation authorized
    Running --> Uncertain: interrupted or effects unknown
    Uncertain --> Planned: evidence and authority reconciled
    Planned --> Held: explicit hold or approval required
    Held --> Planned: decision applied
```

A job’s runtime state and its work item’s readiness convey different information. The app records actual starts and provider outcomes. A queued job is a durable commitment to attempt a start when eligible. An uncertain job may have changed its workspace or an external system and needs reconciliation before that work is repeated.

A PO review applies the decision and report for the exact worker receipt. If the review also proposes follow-up work, each eligible action has its own validation and outcome. If the review omits its required report, the app can request a correction tied to the original receipt. A first correction that returns prose without the required actions can receive one more attempt with the same evidence. After the second incomplete correction, the app records the blocker and stops retrying.

Model, provider, and reasoning effort select the model of a new worker; an existing worker keeps its configuration. When model selection is available, the PO’s structured output offers these fields on every action, so the runtime keeps them on a proposed work item and the app decides that row. In a review’s follow-up work or a saved project plan, the app rejects only the affected work item and records its reason, while the other valid rows and progress apply. Outside a saved plan, a planning result is applied as a whole: a work item with these fields applies nothing from that result and asks the PO for a planning correction. On other actions, these fields still invalidate the result.

When an uncertain turn fences a PO’s workspace, an unstarted review, report follow-up, or hold investigation for a different child can move to its own managed clean workspace. The scheduler checks current authority, source, and attachment bindings before moving it, starting it, and applying its result. Each isolated turn uses Codex’s read-only shell profile and retains the actions permitted for its phase. The original uncertain turn and follow-ups tied to it stay fenced until reconciled.

A completed hold investigation hands its assessment back to planning while its hold remains active. The service verifies the assessment and registers it once under the investigation job ID. The investigation job itself follows its existing completion path. Verified outcomes for other children can reach the PO in a separate planning turn when an older follow-up is fenced. In that isolated turn, the PO can report progress and propose distinct prerequisite work for eligible issue and worker pairs from the current saved plan. The service rejects proposals on unresolved issues, duplicate roles, or unassigned workers and rechecks authority before starting a worker.

Saved worker names use the same exact current-team lookup as ordinary dispatch. The planning turn stores the worker ID and checks the binding again before dispatch and launch. If that lookup makes more work eligible after a completed progress-only turn, the app can schedule one linked planning turn for the new pairs. The original report and outcome deliveries retain their records.

Each planning wake reserves its exact child outcomes. When the service can prove a wake ended before launch, it can return those outcomes to the queue. A clean-workspace failure during preparation or at the start gate records the reason and prevents that isolated wake from being recreated for the same events. If a previously claimed wake becomes stale, its events stay reserved and a notice identifies the affected wake. An uncertain planning wake also retains its reservations and fences that parent. Automatic reconciliation covers worker receipts. Planning effects require separate reconciliation, and team reset returns a conflict while an older fenced follow-up remains pending. An earlier assignment whose blocked plan was reconsidered gets one report wake after its successor work is accepted. If that assignment’s authority changes before the wake starts, for example through a goal change or retirement, the scheduler completes the wake without running it, records a notice, and does not queue another; the earlier plan rows and their replacements stay recorded.

A missing artifact request identifies one blocked plan item and an already visible direct message from its original sender. An operator can reply in that thread with one replacement attachment. For a current eligible worker, the app can queue an evidence-only task through the normal worker gates; its returned attachment requires PO review before the waiting item can resume. The replacement and current project authority are checked again before admission. If the original is gone, the sender can prepare a replacement only from verified inputs and existing authority. A Root-origin request remains waiting with an explicit reason: an exact threaded Root replacement route is not available. Other eligible assignments continue as slots and workspaces become available.

Resource limits bound the size, duration and storage cost of individual runs. Agents are prompted to keep results concise, reduce oversized deliverables within the existing limits, and record progress in their assigned workspace before a deadline. This is guidance, not an automatic checkpoint or general retry mechanism. Agents should remove only their own authorized disposable scratch. A timeout or broken attachment calls for a scoped check of the affected work and its recorded effects; a checkpoint does not establish that an uncertain effect is safe to replay.

## Why these boundaries exist

| Decision | Reason |
| --- | --- |
| One ordinary operator-to-PO handoff | The appointed PO can start planning work from authenticated scope without an internal approval round. |
| Durable dispatch plans and separate admission | Workers can pull ready jobs through PO review and app restart. An issue with a real dependency has a recorded reason and a resume condition. |
| Stable issue and agent identity | Renames and repeated messages preserve ownership. Distinct assignments remain traceable to an actual issue and worker. |
| Persistent workspace and per-job receipts | Workers retain useful workspace state. Review and recovery can inspect what each invocation actually used and produced. |
| Separate approval and unknown-effect state | Product decisions, spend, publication and interrupted external effects need evidence and the right authority before execution continues. |

When tracking progress, look for admitted assignments, recorded worker starts and accepted receipts. A planning receipt describes what the PO proposed. Start and acceptance records show what actually reached execution and review.

## Implementation map

- [Workflow results and message routing](../src/internal/service/workflow.go) apply typed results and enforce role and task authority.
- [PO assignment plans](../src/internal/service/po_assignment_plan.go) record planning intent and reconcile eligible work.
- [Scheduler](../src/internal/service/queue.go) claims jobs, applies provider and task eligibility, and records outcomes.
- [Persistent workspaces](../src/internal/service/persistent_workspace.go) reserve app-owned paths and verify their identity before a worker starts.
- [Artifact recovery](../src/internal/service/po_assignment_artifact_recovery.go) binds evidence requests and replacements to the affected work.
- [Native runner](../src/internal/codexruntime/runner.go) builds the model request, invokes the provider and records recoverable execution evidence.
