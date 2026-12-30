Closed loop, 50 VUs (10 VUs x 10 copies for replay)

| Scenario | Requests | Req/s | p50 ms | p95 ms | p99 ms | Not 200/201 |
|---|---|---|---|---|---|---|
| create_mock_0ms | 90771 | 3026 | 15.3 | 24.4 | 34.4 | 0.00% |
| create_mock_100ms | 13583 | 453 | 106.9 | 116.5 | 149.0 | 0.00% |
| get_charge | 213139 | 10657 | 4.0 | 8.7 | 12.8 | 0.00% |
| list_charges | 3438 | 172 | 277.7 | 423.3 | 581.7 | 0.00% |
| idempotent_replay | 20009 | 1000 | 105.8 | 110.2 | 115.3 | 90.86% |

| Replay counter | Count |
|---|---|
| replay_keys | 1819 |
| replay_burst_201 | 1819 |
| replay_burst_409 | 16371 |
| replay_burst_other | 0 |
| replay_keys_with_multiple_charge_ids | 0 |
| replay_later_retry_201 | 9 |
| replay_later_retry_409 | 1810 |
| replay_later_retry_other | 0 |
