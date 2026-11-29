# Plan: Issue and Grievance Management (IGM 2.0) for delivery

When a seller app has a complaint about a delivery (late, damaged, not delivered), it raises it with us over ONDC. We must acknowledge it, investigate, propose a resolution, and keep a record of every step.

## Sources

| Source | What was read |
|---|---|
| [IGM 2.0 developer guide](https://ondc-official.github.io/ONDC-NTS-Specifications/?branch=release-IGM-2.0.0) | Field list, allowed values, error codes, sample `issue` and `on_issue` |
| [IGM 2.0 testing and log verification](https://docs.google.com/document/d/1SGTCSzxNPtBvBpvtYf0I-MUxQCrYT_I-) | Test cases and mock server |
| [ONDC Workbench](https://workbench.ondc.tech), logistics 1.2.5 | Flow list. Its logistics rules check little beyond the action name |

Not read: the IGM PRD and FAQs, the portal's IGM guidance document, and any rule on mandatory response and resolution times. Read these before building.

## Our role

We are the **respondent**: the seller app (logistics buyer) complains, we answer.

| Message | Direction | Purpose |
|---|---|---|
| `issue` | in | New complaint, or the next step: information, choice of resolution, escalation, closure and rating |
| `on_issue` | out | Our reply, and unsolicited updates |
| `issue_status` | in | "Where does this stand?" |
| `on_issue_status` | out | Current state and the full action trail |

## The complaint

- **Status:** `OPEN` → `PROCESSING` → `RESOLVED` → `CLOSED` (the complainant closes).
- **Level:** `ISSUE`, then `GRIEVANCE` if escalated. At grievance level a Grievance Redressal Officer (GRO) handles it. Beyond that is online dispute resolution (ODR).
- **References:** order, fulfillment, item, provider, transaction.
- **Actions** (append only, never rewritten): `OPEN`, `PROCESSING`, `INFO_REQUESTED`, `INFO_PROVIDED`, `INFO_NOT_AVAILABLE`, `RESOLUTION_PROPOSED`, `RESOLUTION_ACCEPTED`, `RESOLUTION_REJECTED`, `RESOLVED`, `ESCALATED`, `CLOSED`.
- **Resolutions we would offer:** `REFUND` (of the delivery fee), `NO_ACTION`, `CANCEL`, `RETURN`.
- `on_issue` marks what changed in `update_target` (for example `issue.actions`, `APPENDED`).

**Errors:** `IGM001` missing fields, `IGM002` unknown order, `IGM003` unknown fulfillment, `IGM004` unknown item, `IGM005` unknown issue, `IGM006` wrong participant, `IGM007` escalated past the GRO, `IGM008` duplicate complaint, `IGM009` wrong transaction.

## What to build

### Phase A: receive and answer (server)
- Routes `/logistics/issue` and `/logistics/issue_status`, reusing signature checks, replay protection and the job queue.
- Tables `igm_issues` (current state and refs) and `igm_actions` (append-only trail), plus resolutions.
- Match each complaint to a delivery order; return the errors above.
- Send `PROCESSING` automatically on receipt.

### Phase B: handle it (people)
- Admin-only endpoints to list complaints, ask for information, propose resolutions, resolve.
- A simple page in the existing `web` admin area, showing the delivery's timeline, rider and codes used.
- Alert on a new complaint, and warn before a response or resolution time is missed.

### Phase C: escalation and money
- Grievance level with GRO details.
- Record refunds owed against the order. Collection waits for settlement, which is not built.

### Phase D: certify
- Workbench: `ORDER FLOW BASE LINE WITH IGM(v-2.0.0)`, `... NO ACTION`, `... REJECTION`.
- ONDC IGM test cases A (information request, resolution choice) and B (escalation). Case C, seller-raised complaints, is mandatory for retail domains; confirm whether logistics needs it.
- Submit logs, then the live walkthrough the portal asks for.

## Decisions needed from Omni

| Decision | Notes |
|---|---|
| Grievance Redressal Officer | A real person: name, phone, email. Sent to other participants |
| Who answers complaints | And during which hours |
| Response and resolution times | The samples use 2 hours and 1 day; check what ONDC mandates |
| Refund policy | When the delivery fee is refunded, fully or partly, and liability for lost or damaged goods |
| Support contact | Phone and email for the first level |
| ODR provider | Only if required at launch |

## Risks

- **Deadlines are operational, not technical.** Someone must be watching.
- **Money promises:** a proposed refund is a commitment; settlement does not exist yet.
- **Personal data:** complaints carry names, phones and photos. Limit who can see them and decide how long to keep them.
- **Spec drift:** the sample payloads are from the retail domain; verify logistics specifics in the Workbench early (build Phase A, then run the flow before Phase B).

## Status (2026-11-30)

- Phase A: deployed. Workbench `BASE LINE WITH IGM 2.0` steps 1–17 passed.
- Phase B: built, tests pass, not deployed. Complaints desk at `/admin/complaints` on the API server (not in `web`, which has no login), off until `LOGISTICS_ADMIN_TOKEN` is set.
- An accepted resolution is marked `RESOLVED` automatically. Refunds are recorded only; nothing pays them.
- Not built: alerts (new complaints only appear in the log and on the desk), `IGM007` and `IGM009`.
