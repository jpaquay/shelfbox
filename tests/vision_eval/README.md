# Spine-Vision Offline Evaluation Dataset (BT-6)

`dataset.json` defines deterministic, offline evaluation cases formatted for `agents-cli eval` workflows covering ShelfBox's spine-vision batch extraction pipeline.

- **Zero live API calls**: all cases run against synthetic JSON payloads under `internal/vision/testdata/synthetic_eval_cases.json`.
- **Zero personal photos / zero PII**: only classic public-domain titles and synthetic metadata are used.
- **Zero legacy model references**: no deprecated model IDs appear in fixtures or docs.

## Running Offline Eval & Verification

```bash
go test -v -count=1 -run TestSyntheticEvalFixturesAndF1 ./internal/vision/...
go test -count=1 -race -cover ./internal/vision/... ./internal/enrich/...
go test -run='^$' -fuzz=FuzzParseVisionResponse -fuzztime=5s ./internal/vision/...
```

## Thresholds

| Metric | Gate |
|---|---|
| F1 title match | `>= 0.85` |
| Invalid ISBN rate | `0.00` |
| Overlap duplicate rate | `0.00` |
| Schema compliance | `1.00` |
| Auto-accept confidence threshold | `>= 0.70` (`< 0.70` routes to `needs_review`) |
