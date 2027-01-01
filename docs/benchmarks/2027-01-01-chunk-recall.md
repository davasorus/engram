# Chunk retrieval recall benchmark — 2027-01-01

## Setup

- Provider: Tyler AI Gateway, `amazon.nova-2-multimodal-embeddings-v1:0`.
- Embedding dimensions: 1024.
- Database: throwaway `pgvector/pgvector:pg16` testcontainer.
- Query set: 33 synthetic long-runbook queries; each answer is one short section
  among 11 unrelated filler sections, with identical note titles and filler.
- Metric: recall@5, whole-note vectors vs the production chunk+note merge.
  The chunk+note run calls `Engine.Search(..., "semantic")` directly so it
  exercises the same merge and excerpt selection used by the API surfaces.

## Results

| Retrieval | Hits | Recall@5 |
|---|---:|---:|
| Whole-note vectors | 31/33 | 93.9% |
| Chunk + note vectors | 33/33 | 100.0% |

Improvement: 2 additional hits, +6.1 percentage points (+6.5% relative).
The earlier fixture was saturated at 33/33 for both because its filler repeated
the target subject; it was discarded as uninformative.

## Interpretation

Chunk retrieval improved this synthetic long-note case and did not regress any
query. This is not evidence for a universal or 20% production improvement.
The result is specific to the provider, model, dimensions, and fixture shape.
Use a representative query set from the actual vault before making stronger
claims or tuning retrieval.

## Reproduce

```sh
set -a; . ./compose/.env; set +a
ENGRAM_RECALL_BENCH=1 go test -tags=integration \
  -run '^TestRecallBenchmark$' -count=1 -v ./internal/store
```

The test is intentionally opt-in because it requires a real provider and
Docker. Credentials belong in `compose/.env`, not in this file.
