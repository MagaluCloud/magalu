---
sidebar_position: 7
---
# Ipv6

Enable or disable IPv6 connectivity on a Port from the provided tenant_id.

## Usage:
```
mgc network ports ipv6 [port-id] [flags]
```

## Flags:
```
    --cli.list-links enum[=table]   List all available links for this command (one of "json", "table" or "yaml")
    --enable-ipv6                   Enable Ipv6: Activates (true) or deactivates (false) IPv6 connectivity on the port (required)
-h, --help                          help for ipv6
    --port-id string                port_id: ID of the Port (required)
    --subnet-id string              Optional IPv6 subnet ID to attach to the port
```

## Global Flags:
```
    --api-key string           Use your API key to authenticate with the API
-U, --cli.retry-until string   Retry the action with the same parameters until the given condition is met. The flag parameters
                               use the format: 'retries,interval,condition', where 'retries' is a positive integer, 'interval' is
                               a duration (ex: 2s) and 'condition' is a 'engine=value' pair such as "jsonpath=expression"
-t, --cli.timeout duration     If > 0, it's the timeout for the action execution. It's specified as numbers and unit suffix.
                               Valid unit suffixes: ns, us, ms, s, m and h. Examples: 300ms, 1m30s
    --debug                    Display detailed log information at the debug level
    --no-confirm               Bypasses confirmation step for commands that ask a confirmation from the user
-o, --output string            Change the output format. You can use 'yaml', 'json' or 'table'.
-r, --raw                      Output raw data, without any formatting or coloring
    --region enum              Region to reach the service (one of "br-ne1" or "br-se1") (default "br-se1")
    --server-url uri           Manually specify the server to use
```

