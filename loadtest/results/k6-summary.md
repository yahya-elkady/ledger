Closed loop, 50 VUs (10 VUs x 10 copies for replay)

| Scenario | Requests | Req/s | p50 ms | p95 ms | p99 ms | Not 200/201 |
|---|---|---|---|---|---|---|
| create_mock_0ms | 101717 | 3391 | 14.0 | 20.4 | 26.1 | 0.00% |
| create_mock_100ms | 13697 | 457 | 106.0 | 114.0 | 218.1 | 0.00% |
| get_charge | 238825 | 11941 | 3.7 | 7.4 | 10.3 | 0.00% |
| list_charges | 3613 | 181 | 269.6 | 381.7 | 453.3 | 0.00% |
| idempotent_replay | 20548 | 1027 | 1.6 | 105.6 | 107.1 | 81.82% |

| Replay counter | Count |
|---|---|
| replay_keys | 1868 |
| replay_burst_201 | 1868 |
| replay_burst_409 | 16812 |
| replay_burst_other | 0 |
| replay_keys_with_multiple_charge_ids | 0 |
| replay_later_retry_201 | 1868 |
| replay_later_retry_409 | 0 |
| replay_later_retry_other | 0 |
