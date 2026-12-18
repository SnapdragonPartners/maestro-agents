# Architecture Decision Records

This directory holds the **Architecture Decision Records (ADRs)** for
`maestro-agents`: short documents that each capture one significant
architectural decision, its context, and its consequences.

## When to write one

Write an ADR when a technical decision materially affects security,
isolation, data handling, the public API, how agents are run or managed by
orchestrators, or long-term architecture, or when it is hard to reverse or
non-obvious. A structural change lands with its ADR in the same PR.

## Format

Lightweight Nygard style. One decision per file, named
`NNNN-kebab-title.md`, numbered in creation order (four digits, zero
padded). Each ADR has **Status**, **Date**, **Context**, **Decision**,
**Consequences** and **References**.

- ADRs are **append-only**. To change a decision, add a new ADR and set the
  old one's status to `Superseded by ADR-NNNN` (or `Amended by ADR-NNNN`
  for a partial change). Recording an amendment in the old ADR's status
  line, and in the index below, is the only edit an accepted ADR gets;
  so is recording a move.
- Status values: `Proposed`, `Accepted`, `Amended by ADR-NNNN`,
  `Superseded by ADR-NNNN`, `Deprecated`. An ADR whose code moved to
  another repository adds `moved to <repository> as <its ADR>` to its
  status, saying which items, if any, stay in force here; the body stays
  as history.
- Keep them terse and binding. An ADR is a decision, not an essay.
- Retrofitting an ADR for a decision already made is fine; date it to when
  the decision was taken.

Copy [0001](0001-record-architecture-decisions.md)'s structure as the
template.

## Index

| ADR | Title | Status |
|---|---|---|
| [0001](0001-record-architecture-decisions.md) | Record architecture decisions | Accepted |
| [0002](0002-serial-execution-within-an-agent-instance.md) | Serial execution within an agent instance | Accepted |
| [0003](0003-run-model-identities-and-activation-results.md) | Run model: identities, stored status and activation results | Amended by ADR-0007, ADR-0012, ADR-0016, ADR-0024, ADR-0025, ADR-0031, ADR-0034 |
| [0004](0004-execution-record-and-recovery.md) | Execution record and recovery | Amended by ADR-0008, ADR-0011, ADR-0012, ADR-0013, ADR-0014, ADR-0016, ADR-0024, ADR-0025, ADR-0029, ADR-0030, ADR-0033, ADR-0034 |
| [0005](0005-storage-one-fenced-commit.md) | Storage: one fenced commit, and the reference stores | Amended by ADR-0006, ADR-0012, ADR-0024, ADR-0027, ADR-0028 |
| [0006](0006-store-interface.md) | The store interface | Amended by ADR-0008, ADR-0016, ADR-0024, ADR-0027, ADR-0028, ADR-0030 |
| [0007](0007-agent-types-and-the-run-controller.md) | Agent types and the run controller | Amended by ADR-0008, ADR-0009, ADR-0010, ADR-0011, ADR-0012, ADR-0013, ADR-0016, ADR-0025, ADR-0029, ADR-0030 |
| [0008](0008-model-states.md) | Model states | Amended by ADR-0010, ADR-0011, ADR-0012, ADR-0013, ADR-0014, ADR-0016, ADR-0025, ADR-0029, ADR-0030, ADR-0033 |
| [0009](0009-budgets.md) | Budgets | Amended by ADR-0010, ADR-0011, ADR-0014, ADR-0016 |
| [0010](0010-wrap-up-and-the-visible-clock.md) | Wrap-up and the visible clock | Amended by ADR-0014 |
| [0011](0011-manifests.md) | Manifests | Amended by ADR-0012, ADR-0013, ADR-0016, ADR-0025, ADR-0030, ADR-0034 |
| [0012](0012-namespace-confinement.md) | Namespace confinement | Accepted |
| [0013](0013-skills-and-prompt-templates.md) | Skills and prompt templates | Accepted |
| [0014](0014-model-client-and-attempt-admission.md) | The model client and attempt-level admission | Accepted; amended by ADR-0033 |
| [0015](0015-intake-verifier-exporter-and-test-data.md) | The intake agent's verifier, exporter and test data | Amended by ADR-0018, ADR-0021; moved to morris-agents (addepar ADR 0001) |
| [0016](0016-telemetry-logging-and-credentials.md) | Telemetry, logging and credentials | Amended by ADR-0025, ADR-0027, ADR-0029, ADR-0030, ADR-0033, ADR-0034 |
| [0017](0017-the-standalone-host.md) | The standalone host | Amended by ADR-0020, ADR-0021, ADR-0024, ADR-0031 |
| [0018](0018-the-intake-agent-type-and-the-vertical-slice.md) | The intake agent type and the vertical slice | Amended by ADR-0019, ADR-0021; moved to morris-agents (addepar ADR 0002) |
| [0019](0019-the-extraction-agent-reads-the-pdf.md) | The extraction agent reads the PDF | Accepted; moved to morris-agents (addepar ADR 0003) |
| [0020](0020-the-scoring-harness.md) | The scoring harness | Amended by ADR-0021; harness here, intake comparator moved to morris-agents (addepar ADR 0004) |
| [0021](0021-review-writes-approval-and-export.md) | Review writes, approval and export | Amended by ADR-0022, ADR-0023, ADR-0030, ADR-0034; host items here, review and export moved to morris-agents (addepar ADR 0005) |
| [0022](0022-the-review-ui.md) | The review UI: `addepar serve` | Accepted; amended by ADR-0032 (items 5 and 6, with #32 PR B1; item 7, with #32 PR B2); `Host.Watch` and items 5 to 8 here, review UI moved to morris-agents (addepar ADR 0006) |
| [0023](0023-public-strictjson-and-regularfile.md) | Public `strictjson` and `regularfile` for agents in other modules | Amended by ADR-0031 |
| [0024](0024-the-external-contract.md) | The external contract | Proposed; amended by ADR-0026, ADR-0027, ADR-0028, ADR-0029, ADR-0030, ADR-0031, ADR-0032, ADR-0034 |
| [0025](0025-mcp-served-tools.md) | MCP-served tools | Proposed |
| [0026](0026-the-store-wire-form.md) | The store's wire form | Proposed; amended by ADR-0028, ADR-0029, ADR-0030, ADR-0034 |
| [0027](0027-the-postgres-store.md) | The Postgres store | Proposed; amended by ADR-0028, ADR-0034 |
| [0028](0028-artifact-blobs-and-uploads.md) | Artifact content in a blob backend, and streamed uploads | Proposed; amended by ADR-0029, ADR-0032 |
| [0029](0029-published-artifacts.md) | Published artifacts | Proposed |
| [0030](0030-requests-responses-and-display-blocks.md) | Requests, responses and display blocks | Proposed; amended by ADR-0034 |
| [0031](0031-input-sources.md) | Input sources | Proposed; amended by ADR-0032 |
| [0032](0032-the-app-host-and-bundles.md) | The app host and bundles | Proposed; amended by ADR-0034 |
| [0033](0033-model-errors-in-records-and-logs.md) | Model errors in records and logs | Proposed |
| [0034](0034-request-deadlines-reasons-and-expiry.md) | Request deadlines, reasons and expiry | Proposed |
