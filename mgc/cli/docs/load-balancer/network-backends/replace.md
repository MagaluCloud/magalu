---
sidebar_position: 5
---
# Replace

Update Backend by ID

## Usage:
```
mgc load-balancer network-backends replace [load-balancer-id] [backend-id] [flags]
```

## Flags:
```
    --backend-id anyValue                        Backend Id
                                                 Use --backend-id=help for more details (required)
    --cli.list-links enum[=table]                List all available links for this command (one of "json", "table" or "yaml")
    --close-connections-on-host-health-failure   Close Connections On Host Health Failure: Indicates wheter the connections to a unhealthy host should be closed or not (at least one of: boolean)
    --health-check-id string                     Health Check Id: The unique identifier of the associated health check, if applicable (at least one of: uuid)
-h, --help                                       help for replace
    --load-balancer-id uuid                      load_balancer_id: ID of the attached Load Balancer (required)
    --panic-threshold number                     Panic Threshold: Minimum percentage of failed upstreams that load balancer will consider to give an alert (range: 0 - 100)
    --proxy-protocol                             Proxy Protocol: When active the downstream connection is assumed to come from a proxy which places the original coordinates (IP, PORT) into a connection-string. Load Balancer then extracts these and uses them as the remote address.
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

