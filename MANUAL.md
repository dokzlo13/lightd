# Lightd Developer Manual

This document is the complete reference for the Lua scripting API in Lightd.

---

## Table of Contents

1. [Core Concepts](#core-concepts)
   - [Actions](#actions)
   - [Action Context](#action-context)
2. [Hue API](#hue-api)
   - [Immediate Mode](#immediate-mode)
   - [Reconciled Mode](#reconciled-mode)
   - [How Reconciliation Works](#how-reconciliation-works)
3. [Event Sources](#event-sources)
   - [SSE Events](#sse-events)
   - [Scheduler](#scheduler)
   - [Webhooks](#webhooks)
   - [Event Collection (Debouncing)](#event-collection-debouncing)
4. [KV Storage](#kv-storage)
5. [Utilities](#utilities)
   - [Logging](#logging)
   - [Utils](#utils)
   - [HTTP Client](#http-client)
   - [Geo](#geo)
6. [API Reference](#api-reference)

---

> v0.3 uses native Hue V2 IDs and units. Read [migration instructions](docs/MIGRATING_0.3.md) before upgrading.

## Core Concepts

### Actions

Actions are the fundamental unit of logic in Lightd. An action is a named Lua function that runs in response to events (button presses, schedules, webhooks).

```lua
local action = require("action")

action.define("my_action", function(ctx, args)
    -- ctx: action context (actual state, desired state, reconciler, request)
    -- args: table of arguments passed when the action was triggered
    
    log.info("Action triggered with args: " .. args.foo)
end)
```

**Key points:**
- Actions are registered by name and can be triggered by multiple event sources
- The same action can be called from buttons, schedules, webhooks, or programmatically
- All Lua runs on a single-threaded worker - no race conditions

### Running Actions Programmatically

```lua
-- Run an audited action immediately; nested calls receive child invocation IDs
action.run("my_action", { foo = "bar" })
```

### Action Context

Every action receives a `ctx` table with access to system functionality:

| Field | Type | Description |
|-------|------|-------------|
| `ctx.actual` | table | Read current Hue state from the bridge |
| `ctx.desired` | table | Declare desired state for reconciliation |
| `ctx:reconcile()` | function | Trigger reconciliation of dirty resources |
| `ctx:force_reconcile()` | function | Force reconciliation of ALL resources |
| `ctx.request` | table/nil | HTTP request data (webhooks only) |

#### ctx.actual

Query the current state of groups:

```lua
local state, err = ctx.actual:group("10000000-0000-0000-0000-000000000001")
if err then
    log.error("Failed to get group: " .. err)
    return
end

if state.any_on then
    log.info("At least one light is on")
end
if state.all_on then
    log.info("All lights are on")
end
```

#### ctx.desired

Declare action-local desired state; see [native desired-state control](docs/HUE_API.md#desired-state-and-ownership).

#### ctx.request

For webhook-triggered actions, contains HTTP request data:

```lua
action.define("webhook_handler", function(ctx, args)
    if ctx.request then
        local method = ctx.request.method      -- "POST", "GET", etc.
        local path = ctx.request.path          -- "/lights/toggle"
        local body = ctx.request.body          -- raw body string
        local json = ctx.request.json          -- parsed JSON (table or nil)
        local headers = ctx.request.headers    -- table of headers
        local params = ctx.request.path_params -- e.g., { id = "123" }
    end
end)
```

---

## Hue API

The canonical reference is [Native Hue control](docs/HUE_API.md). It covers direct and desired control, snapshots, capability-aware effects/signals, native resource UUIDs, percentage brightness and millisecond transitions.

### Immediate Mode

```lua
local hue = require("hue")
local group, err = hue.group("10000000-0000-0000-0000-000000000001") -- synthetic ID
if err then error(err) end
group:set_brightness(45)
group:set_scene("Relax") -- appearance only; off members stay off
```

Calls raise errors on failure. Immediate external effects cannot be rolled back by a later Lua error. New direct commands supersede older desired retries for the affected lamps.

### Reconciled Mode

```lua
action.define("set_evening_scene", function(ctx,args)
    ctx.desired:group(args.group):preserve_power():set_scene("Relax")
end)
```

An action's desired patches and successful outcome commit atomically on return. Repeated handles accumulate into one resource patch. Each nested action owns a separate frame. An error discards only that action's uncommitted patches. `ctx:reconcile()` commits a checkpoint immediately; `ctx:force_reconcile()` explicitly reasserts stored intent.

### Restoring a returning lamp

This example watches Zigbee reconnects for one managed zone. Any reachable, powered-on peer selects the zone’s current scene. When all peers are off or unreachable, the returning lamp turns off. The automation’s scene-selection action stores the current scene name or UUID in the `scenes` bucket under the zone ID.

```lua
local hue = require("hue")
local action = require("action")
local sse = require("events.sse")
local scenes = require("kv"):bucket("scenes", {persistent = true})
local zone_id = "10000000-0000-4000-8000-000000000001"  -- synthetic

action.define("restore_member", function(ctx, args)
    if not args.owner_id or args.owner_id == "" then return end
    local zone = assert(hue.group(zone_id))
    local returning, peer_on = {}, false
    for _, id in ipairs(zone:members()) do
        local lamp = assert(hue.light(id)):get_state()
        if lamp.owner_id == args.owner_id then
            table.insert(returning, id)
        elseif lamp.reachable and lamp.state.on then
            peer_on = true
        end
    end
    for _, id in ipairs(returning) do
        local desired = ctx.desired:light(id)
        if peer_on then
            desired:on():set_scene(zone_id, assert(scenes:get(zone_id)))
        else
            desired:off()
        end
    end
end)
sse.connectivity("*", "connected", "restore_member", {})
```

### How Reconciliation Works

Persistent per-member authority orders overlapping direct and desired commands. Failed absolute intent retries with bounded backoff and expiry; acknowledged/superseded members are skipped, including after restart. Ordinary periodic checks do not silently enforce physical drift. Imported historical rows are not automatically enacted. See the native API reference for power modes, retry limits and diagnostics.

---

## Event Sources

### SSE Events

The `events.sse` module handles real-time events from the Hue bridge via SSE (Server-Sent Events).

```lua
local sse = require("events.sse")
```

#### Button Events

```lua
-- Basic button handler
sse.button("resource-id", "short_release", "action_name", { extra = "args" })

-- Button actions:
-- "short_release" - brief press
-- "long_press" - held down
-- "long_release" - released after hold
-- "repeat" - repeated while holding (some buttons)
```

#### Rotary Events

```lua
-- Rotary dial handler
sse.rotary("resource-id", "action_name", { some = "args" })

-- Action receives:
-- args.direction: "clock_wise" or "counter_clock_wise"
-- args.steps: number of steps rotated
```

#### Connectivity Events

```lua
-- Device comes online/offline
sse.connectivity("device-id", "connected", "action_name", {})
sse.connectivity("device-id", "disconnected", "action_name", {})
```

#### Light Change Events

```lua
-- React to light state changes
sse.light_change("light-id", "action_name", {
    resource_type = "light"  -- or "grouped_light", "*"
})
```

#### Wildcard Patterns

Use `*` or `|` for pattern matching:

```lua
sse.button("*", "short_release", "any_button", {})           -- any button
sse.button("id1|id2", "short_release", "some_buttons", {})   -- specific set
sse.connectivity("*", "connected", "any_connect", {})        -- any device
```

#### Unbinding Handlers

Dynamically change behavior at runtime:

```lua
sse.unbind_button("resource-id")                    -- remove all handlers
sse.unbind_button("resource-id", "short_release")   -- remove specific action
sse.unbind_rotary("resource-id")
sse.unbind_connectivity("device-id")
sse.unbind_light_change("resource-id")
```

#### SSE Configuration

```yaml
events:
  sse:
    enabled: true             # Set false to disable all SSE events
    min_retry_backoff: "1s"   # Initial delay after disconnect
    max_retry_backoff: "2m"   # Maximum delay (caps exponential growth)
    retry_multiplier: 2.0     # Backoff multiplier per retry
    max_reconnects: 0         # 0 = infinite, or limit attempts
```

When `enabled: false`, all `sse.button()`, `sse.rotary()`, `sse.connectivity()`, and `sse.light_change()` handlers will never trigger.

### Scheduler

The `sched` module provides time-based triggers with astronomical time support. Native atomic policies and offline preview are documented in [POLICY.md](docs/POLICY.md). Definitions are recreated from the script; occurrence cursors and invocation outcomes persist. Fixed DST gap times are skipped and folded times run at the first occurrence once. Periodic intervals must be at least one second.

```lua
local sched = require("sched")
```

#### Schedule Definitions

```lua
sched.define(id, time_expr, action_name, args, opts)
```

| Parameter | Description |
|-----------|-------------|
| `id` | Unique schedule identifier |
| `time_expr` | Time expression (see below) |
| `action_name` | Action to run |
| `args` | Arguments table |
| `opts` | Options: `{ tag = "...", replay = true/false }` |

#### Time Expressions

**Fixed times:**
```lua
sched.define("morning", "07:00", "wake_up", {})
sched.define("night", "23:30", "sleep", {})
```

**Astronomical times:**
```lua
sched.define("dawn", "@dawn", "energize", {})
sched.define("sunrise", "@sunrise", "bright", {})
sched.define("noon", "@noon", "focus", {})
sched.define("sunset", "@sunset", "relax", {})
sched.define("dusk", "@dusk", "dim", {})
```

**With offsets:**
```lua
sched.define("pre_sunset", "@sunset - 30m", "prepare", {})
sched.define("post_sunrise", "@sunrise + 1h", "routine", {})
sched.define("late_morning", "@noon - 2h30m", "meeting", {})
```

#### Options

```lua
sched.define("scene:morning", "@dawn", "set_scene", { scene = "Energize" }, {
    tag = "scene_set",   -- group schedules for queries
    replay = true,       -- latest-per-tag reassertion on boot (default: true)
})

-- replay = false means skip boot recovery for this schedule
sched.define("debug", "00:01", "print_status", {}, { replay = false })
```

#### Periodic Schedules

```lua
sched.periodic("heartbeat", "5m", "check_health", {})
sched.periodic("sync", "1h", "sync_state", {}, { tag = "maintenance" })
```

#### Querying Schedules

```lua
-- Run closest schedule (by time) for a tag
sched.run_closest({ tag = "scene_set", strategy = "NEXT" })  -- next upcoming
sched.run_closest({ tag = "scene_set", strategy = "PREV" })  -- most recent past

-- Get schedule info without running
local info = sched.get_closest({ tag = "scene_set", strategy = "PREV" })
if info then
    log.info("Current schedule: " .. info.id)  -- e.g., "scene:morning"
end

-- List schedules by tag (sorted by time)
local schedules = sched.list({ tag = "scene_set" })
for _, id in ipairs(schedules) do
    log.info("Schedule: " .. id)
end

-- Run specific schedule by ID
local ok, err = sched.run("scene:morning")
```

#### Disabling Schedules

```lua
sched.disable("schedule_id")
```

#### Printing Schedule

```lua
sched.print()                          -- today's schedule
sched.print({ format = "tomorrow" })   -- tomorrow's schedule
```

#### Scheduler Configuration

```yaml
events:
  scheduler:
    enabled: true             # Set false to disable all schedules
    timezone: "Europe/Amsterdam"  # Timezone for all schedule times
    geo:
      enabled: true           # Enable astronomical times (@sunrise, @sunset)
      use_cache: true         # Cache geocoded coordinates in SQLite
      location: "Amsterdam"   # City name for geocoding (uses Nominatim API)
      http_timeout: "10s"     # Timeout for geocoding requests
      # lat: 52.3676          # Optional: provide coords to skip geocoding
      # lon: 4.9041
```

When `scheduler.enabled: false`, `sched.define()` and `sched.periodic()` won't trigger. Astronomical times (`@sunrise`, `@sunset`, etc.) require `geo.enabled: true`. The `timezone` setting is used for all schedule time expressions.

### Webhooks

The `events.webhook` module exposes HTTP endpoints.
Webhook acceptance returns `202` with an ingress receipt. Missing routes return `404`, overload `429`, and unavailable/shutting-down admission `503`. A receipt is not physical completion or a promise to replay after a crash. Action return values do not become the HTTP response body.



```lua
local webhook = require("events.webhook")
```

#### Defining Endpoints

```lua
webhook.define("POST", "/lights/toggle", "toggle_lights", {})
webhook.define("GET", "/status", "get_status", {})
webhook.define("PUT", "/scene/{name}", "set_scene", {})
```

#### Path Parameters

```lua
webhook.define("POST", "/group/{id}/scene/{scene}", "set_group_scene", {})

action.define("set_group_scene", function(ctx, args)
    local id = ctx.request.path_params.id
    local scene = ctx.request.path_params.scene
    
    local group, _ = hue.group(id)
    group:set_scene(scene)
end)
```

#### Request Body

```lua
action.define("handle_json", function(ctx, args)
    if ctx.request.json then
        local brightness = ctx.request.json.brightness
        local scene = ctx.request.json.scene
        -- use values
    end
end)
```

#### Webhook Configuration

```yaml
events:
  webhook:
    enabled: true           # Set false to disable webhook server
    host: "0.0.0.0"         # Bind address
    port: 8081              # HTTP server port
```

When `enabled: false`, the webhook HTTP server won't start and `webhook.define()` endpoints won't be accessible.

### Event Collection (Debouncing)

The `collect` module provides middleware for aggregating rapid events.

```lua
local collect = require("collect")
```

#### Double-Click Detection

```lua
-- Define a reducer that counts clicks
local function click_counter(events)
    return { click_count = #events }
end

-- Use collect.quiet: flush after Nms of no new events
sse.button("button-id", "short_release", "handle_click", {
    middleware = collect.quiet(350, click_counter)  -- 350ms window
})

action.define("handle_click", function(ctx, args)
    if args.click_count >= 2 then
        log.info("Double click!")
    else
        log.info("Single click")
    end
end)
```

#### Rotary Accumulation

```lua
-- Accumulate rotary steps during rapid rotation
local function rotary_accumulator(events)
    local total = 0
    for _, e in ipairs(events) do
        local sign = e.direction == "counter_clock_wise" and -1 or 1
        total = total + (e.steps or 0) * sign
    end
    return {
        direction = total >= 0 and "clock_wise" or "counter_clock_wise",
        steps = math.abs(total)
    }
end

sse.rotary("rotary-id", "adjust_brightness", {
    middleware = collect.quiet(80, rotary_accumulator)  -- 80ms quiet period
})
```

#### Collection Types

| Function | Description |
|----------|-------------|
| `collect.quiet(ms, reducer)` | Flush after `ms` of no new events |
| `collect.count(n, reducer)` | Flush after `n` events |
| `collect.interval(ms, reducer)` | Flush every `ms` |

#### Reducer Function

The reducer receives an array of events and returns a merged result:

```lua
local function my_reducer(events)
    -- events: array of event tables
    -- Return: table that becomes args for the action
    return { count = #events, first = events[1] }
end
```

---

## KV Storage

The `kv` module provides persistent key-value storage backed by SQLite.

```lua
local kv = require("kv")
```

#### Buckets

Data is organized into buckets:

```lua
-- Create/get a bucket
local scenes = kv:bucket("scenes", { persistent = true })   -- survives restarts
local cache = kv:bucket("cache", { persistent = false })    -- memory only
```

#### Operations

```lua
-- Store value
scenes:store("group_1", "Relax")

-- Store with TTL (seconds)
cache:store("temp", 42, { ttl = 300 })  -- expires in 5 minutes

-- Get value (nil if not found or expired)
local scene = scenes:get("group_1")

-- Check existence
if scenes:exists("group_1") then
    -- key exists
end

-- Delete key
scenes:delete("group_1")  -- returns true if deleted

-- List all keys
local keys = scenes:keys()
for _, key in ipairs(keys) do
    log.info("Key: " .. key)
end

-- Clear bucket
scenes:clear()
```

#### Bucket Management

```lua
-- Check if bucket exists
if kv:exists("scenes") then ... end

-- Delete entire bucket
kv:delete("scenes")

-- List all buckets
local buckets = kv:list()
```

#### KV Configuration

```yaml
kv:
  cleanup_interval: "5m"    # How often to remove expired keys (TTL cleanup)
```

---

## Utilities

### Logging

The `log` module provides structured logging:

```lua
local log = require("log")

log.debug("Debug message")
log.info("Info message")
log.warn("Warning message")
log.error("Error message")

-- With structured fields
log.info("Group toggled", { group = "1", action = "on" })
```

#### Logging Configuration

```yaml
log:
  level: "info"           # debug, info, warn, error
  use_json: false         # JSON format (recommended for production)
  colors: true            # Colorize text output (ignored when use_json=true)
```

### Utils

The `utils` module provides utility functions:

```lua
local utils = require("utils")
```

#### Time Functions

```lua
-- Sleep (blocks Lua execution)
utils.sleep(500)  -- milliseconds

-- Current Unix timestamp (seconds)
local ts = utils.time_now()

-- Current Unix timestamp (milliseconds)
local ms = utils.time_ms()

-- Format timestamp to string (Go time format)
utils.time_format(ts, "2006-01-02 15:04:05")  -- "2024-01-15 14:30:00"
utils.time_format(ts, "15:04")                 -- "14:30"
utils.time_format(ts, "Mon Jan 2")             -- "Mon Jan 15"
utils.time_format(nil, "15:04")                -- current time formatted
```

#### JSON Functions

```lua
-- Encode table to JSON string
local json_str, err = utils.json_encode({ name = "test", value = 42 })
-- Returns: '{"name":"test","value":42}', nil

-- Decode JSON string to table
local tbl, err = utils.json_decode('{"foo": "bar", "num": 123}')
-- Returns: { foo = "bar", num = 123 }, nil
```

#### Math Functions

```lua
-- Clamp value between min and max
utils.clamp(300, 1, 254)   -- 254
utils.clamp(-10, 0, 100)   -- 0

-- Round to decimal places (default: 0)
utils.round(3.14159)       -- 3
utils.round(3.14159, 2)    -- 3.14

-- Linear interpolation
utils.lerp(0, 100, 0.5)    -- 50
utils.lerp(0, 254, 0.75)   -- 190.5

-- Map value from one range to another
utils.map_range(50, 0, 100, 0, 254)  -- 127 (percentage to brightness)
utils.map_range(127, 0, 254, 0, 100) -- 50 (brightness to percentage)
```

#### String Functions

```lua
-- Split string by separator
utils.split("a,b,c", ",")        -- {"a", "b", "c"}
utils.split("hello world", " ")  -- {"hello", "world"}

-- Trim whitespace
utils.trim("  hello  ")          -- "hello"

-- Join array with separator
utils.join({"a", "b", "c"}, ",")     -- "a,b,c"
utils.join({"hello", "world"}, " ")  -- "hello world"

-- String prefix/suffix checks
utils.starts_with("/api/lights", "/api/")  -- true
utils.ends_with("config.json", ".json")    -- true
```

#### Table Functions

```lua
-- Get table keys as array
local t = { a = 1, b = 2, c = 3 }
utils.keys(t)    -- {"a", "b", "c"} (order not guaranteed)

-- Get table values as array
utils.values(t)  -- {1, 2, 3} (order not guaranteed)

-- Deep copy a table
local original = { nested = { value = 42 } }
local copy = utils.deep_copy(original)
copy.nested.value = 100
-- original.nested.value is still 42

-- Merge tables (t2 overrides t1)
local defaults = { timeout = 30, retries = 3 }
local config = { timeout = 60 }
local merged = utils.merge(defaults, config)
-- merged = { timeout = 60, retries = 3 }
```

#### Other Functions

```lua
-- Generate UUID v4
local id = utils.uuid()  -- "550e8400-e29b-41d4-a716-446655440000"

-- Get environment variable (nil if not set)
local token = utils.env("HUE_TOKEN")
local debug = utils.env("DEBUG") or "false"
```

### HTTP Client

The `clients.http` module provides an HTTP client for making external API requests.

```lua
local http = require("clients.http")
```

#### Making Requests

```lua
-- GET request
local resp, err = http.get("https://api.example.com/data")
if err then
    log.error("Request failed: " .. err)
    return
end

-- POST request with JSON body
local resp, err = http.post("https://api.example.com/data", '{"key": "value"}', {
    headers = { ["Content-Type"] = "application/json" }
})

-- PUT request
local resp, err = http.put("https://api.example.com/resource/1", '{"updated": true}', {
    headers = { ["Content-Type"] = "application/json" }
})

-- DELETE request
local resp, err = http.delete("https://api.example.com/resource/1")

-- PATCH request
local resp, err = http.patch("https://api.example.com/resource/1", '{"field": "new"}')

-- Generic request (for full control)
local resp, err = http.request("OPTIONS", "https://api.example.com/resource")
```

#### Request Options

```lua
local resp, err = http.get("https://api.example.com/data", {
    headers = {
        ["Authorization"] = "Bearer token123",
        ["Accept"] = "application/json",
    },
    timeout = 5000,  -- timeout in milliseconds (overrides default)
})
```

#### Response Structure

```lua
local resp, err = http.get("https://api.example.com/users/1")

if err then
    log.error("Request failed: " .. err)
    return
end

-- Response fields:
resp.status       -- HTTP status code (number, e.g., 200)
resp.status_text  -- Full status line (string, e.g., "200 OK")
resp.ok           -- true if status is 2xx (boolean)
resp.body         -- Response body as string
resp.json         -- Parsed JSON if Content-Type is application/json (table or nil)
resp.headers      -- Response headers (table)

-- Example: Check status and use JSON
if resp.ok and resp.json then
    log.info("User name: " .. resp.json.name)
end

-- Example: Access headers
local content_type = resp.headers["Content-Type"]
```

#### Home Assistant Integration Example

```lua
local http = require("clients.http")
local utils = require("utils")

-- Call Home Assistant REST API
action.define("notify_ha", function(ctx, args)
    local ha_url = utils.env("HA_URL") or "http://homeassistant.local:8123"
    local ha_token = utils.env("HA_TOKEN")
    
    local body = utils.json_encode({
        entity_id = "light.living_room",
        brightness = 255
    })
    
    local resp, err = http.post(ha_url .. "/api/services/light/turn_on", body, {
        headers = {
            ["Authorization"] = "Bearer " .. ha_token,
            ["Content-Type"] = "application/json"
        }
    })
    
    if err then
        log.error("HA request failed: " .. err)
        return
    end
    
    if resp.ok then
        log.info("Home Assistant notified successfully")
    else
        log.error("HA returned error: " .. resp.status)
    end
end)
```

#### Configuration

```yaml
clients:
  http:
    enabled: true                 # Enable/disable HTTP client module
    timeout: "30s"                # Default request timeout
    allow_domains: ""             # Comma-separated whitelist (empty = all allowed)
                                  # Example: "*.home-assistant.io,homeassistant.local"
    insecure_skip_verify: false   # Skip TLS certificate verification
    max_response_size: 1048576    # Max response body size in bytes (1MB)
```

**Domain Wildcards:**
- `*.example.com` - matches `api.example.com`, `foo.bar.example.com`, and `example.com`
- `example.com` - matches `example.com` and any subdomain like `api.example.com`

**Docker environment variable:**
```bash
HTTP_CLIENT_ALLOW_DOMAINS="*.home-assistant.io,homeassistant.local,192.168.1.100"
```

When `enabled: false`, `require("clients.http")` will raise an error and the module won't be available.

### Geo

The `geo` module provides astronomical time calculations:

```lua
local geo = require("geo")

-- Get today's astronomical times (Unix timestamps)
-- Uses the location configured in scheduler.geo
local times = geo.today()
if times then
    local dawn = times.dawn
    local sunrise = times.sunrise
    local noon = times.noon
    local sunset = times.sunset
    local dusk = times.dusk
    local midnight = times.midnight
end

-- Get configured location info
local loc = geo.location()
if loc then
    print(loc.name)       -- "Amsterdam, ..."
    print(loc.lat)        -- 60.17
    print(loc.lon)        -- 24.94
    print(loc.timezone)   -- "Europe/Amsterdam"
end
```

---

## API Reference

### action

| Function | Signature | Description |
|----------|-----------|-------------|
| `define` | `action.define(name, fn)` | Register an action |
| `run` | `action.run(name, args)` | Run action immediately |

### sched

| Function | Signature | Description |
|----------|-----------|-------------|
| `define` | `sched.define(id, time_expr, action, args, opts)` | Define daily schedule |
| `periodic` | `sched.periodic(id, interval, action, args, opts)` | Define periodic schedule |
| `run_closest` | `sched.run_closest({tag, strategy})` | Run closest matching schedule |
| `get_closest` | `sched.get_closest({tag, strategy})` | Get closest without running |
| `list` | `sched.list({tag})` | List schedule IDs |
| `run` | `sched.run(id)` | Run schedule by ID |
| `disable` | `sched.disable(id)` | Remove schedule |
| `print` | `sched.print(opts)` | Print schedule to log |

### hue

See the complete [native module/object reference](docs/HUE_API.md). Factories are `hue.group(UUID)` and `hue.light(UUID)`; listing/refresh are `groups()`, `lights()`, `scenes()` and `refresh()`. Resource methods include power, percentage brightness, CT/XY/HSV, sparse updates, scene application, snapshots/restoration, effects and signaling. Old V1 field names are rejected with migration guidance.

### events.sse

| Function | Signature | Description |
|----------|-----------|-------------|
| `button` | `sse.button(id, action, handler, args)` | Button handler |
| `rotary` | `sse.rotary(id, handler, args)` | Rotary handler |
| `connectivity` | `sse.connectivity(id, status, handler, args)` | Connectivity handler |
| `light_change` | `sse.light_change(id, handler, args)` | Light state handler |
| `unbind_button` | `sse.unbind_button(id, action?)` | Remove button handler |
| `unbind_rotary` | `sse.unbind_rotary(id)` | Remove rotary handler |
| `unbind_connectivity` | `sse.unbind_connectivity(id, status?)` | Remove connectivity handler |
| `unbind_light_change` | `sse.unbind_light_change(id, type?)` | Remove light handler |

### events.webhook

| Function | Signature | Description |
|----------|-----------|-------------|
| `define` | `webhook.define(method, path, handler, args)` | Define endpoint |

### kv

| Function | Signature | Description |
|----------|-----------|-------------|
| `bucket` | `kv:bucket(name, opts)` | Get/create bucket |
| `exists` | `kv:exists(name)` | Check bucket exists |
| `delete` | `kv:delete(name)` | Delete bucket |
| `list` | `kv:list()` | List bucket names |

### kv.bucket

| Method | Signature | Description |
|--------|-----------|-------------|
| `store` | `:store(key, value, opts?)` | Store value |
| `get` | `:get(key)` | Get value |
| `exists` | `:exists(key)` | Check key exists |
| `delete` | `:delete(key)` | Delete key |
| `keys` | `:keys()` | List keys |
| `clear` | `:clear()` | Clear all keys |

### collect

| Function | Signature | Description |
|----------|-----------|-------------|
| `quiet` | `collect.quiet(ms, reducer)` | Debounce by quiet period |
| `count` | `collect.count(n, reducer)` | Collect N events |
| `interval` | `collect.interval(ms, reducer)` | Collect over interval |

### log

| Function | Signature | Description |
|----------|-----------|-------------|
| `debug` | `log.debug(msg, fields?)` | Debug log |
| `info` | `log.info(msg, fields?)` | Info log |
| `warn` | `log.warn(msg, fields?)` | Warning log |
| `error` | `log.error(msg, fields?)` | Error log |

### utils

| Function | Signature | Description |
|----------|-----------|-------------|
| `sleep` | `utils.sleep(ms)` | Sleep for milliseconds |
| `time_now` | `utils.time_now()` | Current Unix timestamp (seconds) |
| `time_ms` | `utils.time_ms()` | Current Unix timestamp (milliseconds) |
| `time_format` | `utils.time_format(ts?, fmt?)` | Format timestamp to string |
| `json_encode` | `utils.json_encode(table)` | Table to JSON string |
| `json_decode` | `utils.json_decode(string)` | JSON string to table |
| `clamp` | `utils.clamp(val, min, max)` | Clamp value to range |
| `round` | `utils.round(val, decimals?)` | Round to decimal places |
| `lerp` | `utils.lerp(a, b, t)` | Linear interpolation |
| `map_range` | `utils.map_range(v, in_min, in_max, out_min, out_max)` | Map value between ranges |
| `split` | `utils.split(str, sep?)` | Split string to array |
| `trim` | `utils.trim(str)` | Trim whitespace |
| `join` | `utils.join(arr, sep?)` | Join array to string |
| `starts_with` | `utils.starts_with(str, prefix)` | Check string prefix |
| `ends_with` | `utils.ends_with(str, suffix)` | Check string suffix |
| `keys` | `utils.keys(table)` | Get table keys as array |
| `values` | `utils.values(table)` | Get table values as array |
| `deep_copy` | `utils.deep_copy(table)` | Deep copy a table |
| `merge` | `utils.merge(t1, t2)` | Merge tables (t2 overrides t1) |
| `uuid` | `utils.uuid()` | Generate UUID v4 |
| `env` | `utils.env(name)` | Get environment variable |

### clients.http

| Function | Signature | Description |
|----------|-----------|-------------|
| `get` | `http.get(url, opts?)` | HTTP GET request |
| `post` | `http.post(url, body?, opts?)` | HTTP POST request |
| `put` | `http.put(url, body?, opts?)` | HTTP PUT request |
| `delete` | `http.delete(url, opts?)` | HTTP DELETE request |
| `patch` | `http.patch(url, body?, opts?)` | HTTP PATCH request |
| `request` | `http.request(method, url, body?, opts?)` | Generic HTTP request |

#### clients.http response

| Field | Type | Description |
|-------|------|-------------|
| `status` | number | HTTP status code (e.g., 200) |
| `status_text` | string | Full status line (e.g., "200 OK") |
| `ok` | boolean | True if status is 2xx |
| `body` | string | Response body |
| `json` | table/nil | Parsed JSON if Content-Type is application/json |
| `headers` | table | Response headers |

### geo

| Function | Signature | Description |
|----------|-----------|-------------|
| `today` | `geo.today()` | Get today's astronomical times (uses configured location) |
| `location` | `geo.location()` | Get configured location info (name, lat, lon, timezone) |

### ctx (Action Context)

| Field/Method | Type | Description |
|--------------|------|-------------|
| `ctx.actual` | table | Actual state accessor |
| `ctx.desired` | table | Desired state builder |
| `ctx.request` | table/nil | HTTP request (webhooks) |
| `ctx:reconcile()` | function | Trigger reconciliation |
| `ctx:force_reconcile()` | function | Force full reconciliation |

### ctx.actual

| Method | Signature | Description |
|--------|-----------|-------------|
| `group` | `:group(id) -> ({all_on, any_on}, err)` | Get group state |

### ctx.desired:group / ctx.desired:light

Builders support `on`, `off`, `toggle`, `preserve_power`, `next_on`, `set_brightness`, `set_color`, `set_hsv`, `set_ct`, `set_transition` and group `set_scene`/`clear_scene`. The light builder accepts `set_scene(group_id, scene_name_or_uuid)` to copy one lamp’s appearance from a scene. Use native UUIDs and units. See [desired state and ownership](docs/HUE_API.md#desired-state-and-ownership) for commit, mode replacement and power semantics.
