# LogCLI command reminders

```bash
logcli --help
logcli query --help
logcli labels --help
logcli series --help
logcli fmt '<logql>'
logcli instant-query '<metric logql>'
logcli stats '{job="varlogs"}'
logcli volume --since=24h '{job="varlogs"}'
logcli volume_range --since=24h --step=1h '{job="varlogs"}'
logcli detected-fields '{job="varlogs"} | logfmt'
logcli delete list
```

Default server: `http://localhost:3100` (`LOKI_ADDR`).

Output modes: `-o default|raw|jsonl`.
