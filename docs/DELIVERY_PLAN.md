# Delivery plan: ONDC logistics provider, Bengaluru, bikes

Omni joins ONDC as a logistics service provider (LSP). Other businesses' apps (LBNPs) ask for a delivery; our riders pick up and drop directly.

| | |
|---|---|
| Domain | `ONDC:LOG10` (P2P), contract version 1.2.5 |
| Contract | https://docs.google.com/document/d/1vz1Iawvy4ucUAX1xo-BCNsvm-BZSJFeN80vgwjNI-kc |
| Test cases and FAQs | https://github.com/ONDC-Official#enabled-domains |
| Portal profile | Logistics (B2C), seller, `16219-36442`; no subscription yet |

This plan is based on a partial reading of the contract. Read the relevant section again before building each phase.

## What we must do

**Messages:** `search`, `init`, `confirm`, `status`, `track`, `cancel`, `update`, each answered with its `on_` callback. Unsolicited `on_status` and `on_cancel` as things happen. There is no `select`.

**Immediate delivery** (the first and only category at launch):
- Turnaround under 60 minutes, same day.
- `on_init` states whether a rider is really available (`inline_check_for_rider`).
- `confirm` carries `ready_to_ship`, the retail order reference and optional static pickup and delivery codes. Reject with 65005 if conditions are not met, 60004 if no rider is free.
- `update` tells us when the parcel is ready.
- Rider sets `At-pickup` on reaching the pickup area.

**States:** Pending, Searching-for-Agent, Agent-assigned, At-pickup, Order-picked-up, Out-for-delivery, At-delivery, Order-delivered, Cancelled.

**Failed delivery (RTO):** a separate return fulfillment (`RTO-Initiated`, then `RTO-Delivered` or `RTO-Disposed`), priced in the quote.

**Also:** feature list published in `on_search` (reject unsupported features with 61001), cancellation fees by state, issue handling (IGM), settlement and reconciliation, network observability.

## What we have

| Reusable as is | Needs adapting | Missing |
|---|---|---|
| Signing, registry lookup, challenge, replay protection, job queue, audit log | Rider matching and offers (built for passengers) | All logistics messages |
| Driver accounts, onboarding, location | Pricing (ride fares to delivery rate card) | Pickup and delivery codes, proof, RTO |
| Tracking page | OTP flow (one at pickup; deliveries need pickup and drop) | Job screens in the driver app |
| | One ONDC domain and identity per server | IGM, settlement, observability |

The driver app today reads delivery screenshots and orders the stops. It cannot receive a job.

## Phases

Each phase ends with passing tests. Build in a separate package (`internal/logistics`) and leave ride hailing disabled, not deleted.

1. **Foundations.** Switch ride-hailing ONDC off. Create a test database. Resolve the identity question below, then add the pre-production subscription.
2. **Quote and book.** `search`/`on_search`, `init`/`on_init`, `confirm`/`on_confirm`, delivery rate card, serviceability (radius and weight limit), delivery data tables.
3. **Fulfil.** Offer jobs to riders, state changes, `status`, `track`, `update`, `cancel`, pickup and delivery codes, RTO.
4. **Driver app.** Go online, receive and accept a job, navigate, At-pickup, pickup code, delivery code or photo, failed delivery, cash to collect.
5. **Certification.** ONDC Workbench and log validation, IGM, settlement, observability, static terms and disclosures.
6. **Pilot.** A few riders in one area of Bengaluru before widening.

Cash on delivery, call masking, surge, FIFO and weight-difference charges are left out of the first release.

## Decisions needed

| Decision | Suggested start |
|---|---|
| Price per delivery | A base fee for the first 2 km plus a per-km rate. Check partner rates first; ₹25–50 is an unverified assumption |
| Service area | One cluster, not all of Bengaluru |
| Weight limit | What a bike bag holds, for example 10 kg |
| Hours | The hours you can actually staff |
| Cash on delivery | Not at launch |
| Return-to-origin charge | A share of the forward fee |
| Riders | How many, and how they are paid |

## Risks and unknowns

- **Identity.** `api.omnimu.in` is already subscribed for `ONDC:TRV10`, and the server holds one key set. Confirm whether the delivery subscription reuses those keys or issues new ones **before** subscribing. If new, store both or use a second host name.
- **Money.** Fees may not cover rider pay and costs. Settle this before phase 3.
- **Supply.** Quoting without a free rider causes rejections and penalties.
- **Database distance.** The server is in Central India and the live database in US East. Move them together before a pilot.
- **Shared data.** The Node backend still uses the same database.
