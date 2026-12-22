# CLAUDE.md

This repository is the official component library for the cherry framework (`github.com/cherry-game/components`). It provides optional, reusable components for cherry applications, and each component is an independent Go module in its own directory.

## Build & Test

Each subdirectory is an independent Go module; there is no `go.mod` at `components/` root, so run commands from the component directory:

```bash
cd cron && go build ./... && go test ./...   # any component works the same way
cd etcd && go test -run TestUpdateSetting ./...   # single test; add -count=1 for no cache, -race for etcd/gin/data-config
```

`F:\f1-21\server-gowork\go.work` `use`s every module and replaces cherry plus `data-config`/`etcd`/`gin`/`gops`/`gorm`/`mongo` `v1.8.0` with local dirs (`cron` is `use` only); `components/.gitignore` ignores `go.work`/`go.work.sum`. Go `1.26.0` (workspace `1.26.3`).

Test caveats: `cron/cron_test.go` is a manual demo whose `TestAddEveryDayFunc` calls blocking `cron.Run()`, so `go test ./...` in `cron/` hangs; `mongo/component_test.go` (`TestConnect`) expects MongoDB at `mongodb://localhost:27017` (unreachable only warns); `etcd/component_etcd_test.go` is offline (fake `IApplication`), no etcd server needed.

Maintenance scripts (`components/`, bash/MSYS): `go_mod.sh` runs `go mod tidy` in all seven modules; `ver.sh` replaces the `cherry vX.Y.Z` dependency in every `**/go.mod` via `sed` (cherry only); `tag.sh` creates annotated `<module>/v<number>` tags (`auto tag`, no push). `ver.sh`/`tag.sh` prompt for the version.

## Test File Naming

Unit test files follow `<source_file>_test.go`. Only performance/concurrency tests get dedicated files:

- Functional tests for a source file all live in `<source_file>_test.go` (`<source_file>` is the tested source file name without `.go`, e.g. `component_test.go` tests `component.go`).
- Concurrency tests go in `<source_file>_concurrent_test.go`; performance/benchmark tests go in `<source_file>_benchmark_test.go`.
- Do not use names unrelated to the source file (e.g. `handler_test.go`, `concurrency_test.go`, `xxx_close_test.go`).
- Pure helper/mock/TestMain files (e.g. `mock_test.go`, `main_test.go`) are exempt.

## Architecture

Separate git repo (`git@github.com:cherry-game/components.git`); each component is module `github.com/cherry-game/components/<dir>` (non-idiomatic package aliases like `cherryGORM`, `cherryETCD`).

| Dir | Package | Component `Name()` | Profile keys |
|-----|---------|--------------------|--------------|
| `cron/` | `cherryCron` | `cron_component` | none |
| `data-config/` | `cherryDataConfig` | `data_config_component` | `data_config` |
| `etcd/` | `cherryETCD` | `discovery` (inherited) | `cluster.etcd`, `cluster.discovery.mode` |
| `gin/` | `cherryGin` | `gin_component_<name>` | none |
| `gops/` | `cherryGops` | `gops_component` | none |
| `gorm/` | `cherryGORM` | `gorm_component` | `db`, node settings `db_id_list` |
| `mongo/` | `cherryMongo` | `mongo_component` | `mongo`, node settings `mongo_id_list` |

### Component registration and lifecycle

Contracts in `cherry/facade/component.go`: `IComponent` (`Name()`, `App()`); `IComponentHandler` adds `SetApp`/`Init`/`OnAfterInit`/`OnRunning`/`OnBeforeStop`/`OnStop`. `cfacade.ComponentBase` provides `App`/`SetApp` and no-op hooks; its `Name()` panics, so every component overrides it (etcd inherits `"discovery"` from `ComponentDefault`).

1. `cherry.Configure(profileFilePath, nodeID, isFrontend, mode)` or `cherry.ConfigureNode(node, isFrontend, mode)` returns `*cherry.AppBuilder` and initializes the global profile.
2. Call `app.Register(component)` **before** `app.Startup()`; `Application.Register` is ignored after startup, and duplicate names panic in `AppBuilder` composition.
3. Startup runs `SetApp → Init → OnAfterInit → OnRunning` over `cluster → discovery → custom (registration order) → actorSystem → parser connectors`. `OnRunning` runs on the main goroutine after the app is running: start goroutines/timers, never block.
4. Shutdown runs `OnBeforeStop → OnStop` over `connectors → actorSystem → custom → discovery → cluster`, each wrapped in `cutils.Try` (panics are logged).

Discovery components implement `cfacade.IDiscoveryComponent` and register in the discovery registry before `Startup` (`cherryDiscovery.Register(cherryETCD.New())` or `app.SetDiscovery(...)`); `cluster.discovery.mode` selects `"default"`/`"nats"`/`"etcd"`. Built-in `cluster`/`discovery`/`actorSystem` are framework-managed; never `app.Register` them.

```go
app := cherry.ConfigureNode(node, false, cherry.Cluster) // or cherry.Configure(path, nodeID, isFrontend, mode)
app.Register(cherryCron.New())                          // cfacade.IComponentHandler
app.Register(cherryDataConfig.New())
app.Register(cherryGops.New())                          // agent.Options optional
app.Register(cherryGORM.NewComponent())
app.Register(cherryMongo.NewComponent())
app.Register(cherryGin.NewHttp("web_server", address))  // also New / NewHttps
app.Startup()

cherryDiscovery.Register(cherryETCD.New())              // profile cluster.discovery.mode = "etcd"
```

Some component READMEs reference removed cherry APIs (`cherry.RegisterComponent`, `cherry.Run`, `cherryCron.RegisterComponent`); use `Configure`/`ConfigureNode` + `Register` + `Startup` as above. Config: `cprofile.GetConfig(...)` (after `cprofile.Init`), `App().Settings()`; `ProfileJSON` wraps `jsoniter.Any`; `GetDuration` returns a raw integer as `time.Duration` (multiply by unit).

## Key Conventions

- Code comments in English; test naming per "Test File Naming"; `Name()` unique per `Application` (duplicates panic); `Register` after `Startup` rejected.
- Constructors for stateful components: `gorm.NewComponent()`/`mongo.NewComponent()` allocate maps (`&Component{}` panics on `Init`); `gin.New` assumes a non-empty address.
- `cprofile.GetConfig` panics before `cprofile.Init`; `OnRunning` runs on the main goroutine, so only start background work there.
- Discovery backends register via `cherry/net/discovery.Register` (mode-keyed global map), not `AppBuilder.Register`.

### Global State (package-level singletons)

- `cherry/profile` (`cfg`), `cherry/logger` (`DefaultLogger`), `cherry/net/discovery` (`discoveryMap`); `cron/` `_cron` (one scheduler per process); `data-config/` `parserMap`/`dataSourceMap` hold shared instances, not factories.
- Multiple `Application` instances in one process conflict on these.

## Module Reference

- **cron (`cherryCron`)** — `Name = "cron_component"`; `New(opts ...cron.Option) cfacade.IComponentHandler`; `Init` starts / `OnStop` stops, no profile config. Global `_cron` uses `cron.WithSeconds()` + `cron.Recover` (6-field specs); `AddEveryDayFunc`/`AddEveryHourFunc` take seconds last, `AddDurationFunc` truncates to seconds.
- **data-config (`cherryDataConfig`)** — `Name = "data_config_component"`; `New() *Component`. Profile `data_config` selects `parser` (default `"json"`) and `data_source` (`"file"`/`"redis"`; keys in `source_file.go`/`source_redis.go`). Registries hold shared `ParserJson`/`SourceFile`/`SourceRedis` instances (`RegisterParser`, `RegisterSource`). Init loads/parses registered `IConfig`s (`OnLoad` → `OnAfterLoad`) and subscribes to reloads; `OnStop` stops the source.
- **etcd (`cherryETCD`)** — `New() *Component`; embeds `cdiscovery.ComponentDefault`; `Mode() == "etcd"`, `Name()` `"discovery"`; `IDiscoveryComponent` compile-time check; register via discovery registry. `Init` needs `cluster.etcd` (`clog.Fatalf`), uses `prefix` namespace; `OnRunning` starts `runLoop` once (`OnStop` cancels and waits if started). `runLoop` leases/keeps alive, writes `/cherry/node/<nodeID>`, reconciles and watches `PUT`/`DELETE`; cleanup deletes own key, cancels session, closes client. Self member is locally authoritative; `UpdateSetting(s)` syncs only with an active lease (`leaseID != 0`). Inherits `ComponentDefault` APIs (members immutable/read-only).
- **gin (`cherryGin`)** — `Name() = "gin_component_" + name`; `New`/`NewHttp`/`NewHttps`; `OnAfterInit` sets `IApplication`, starts `go Run()`; `OnStop` stops controllers then shuts down (5s). `gin.New()` has no default middleware; `init()` sets `gin.ReleaseMode`; `Options` cover timeouts/headers/cert-key. `Register(controllers ...IController) *Component`, `Engine()`, `Use`, `Static`, `StaticFile`; `IController` = `PreInit`/`Init`/`Stop`; `BaseController` (`Group`/`Any`/`GET`/`POST`); middleware `GinZap`/`RecoveryWithZap`/`Cors`/`MaxConnect`; `Context` wraps `*gin.Context` (`gin/context.go`).
- **gops (`cherryGops`)** — `New(options ...agent.Options) *Component` (only `options[0]`); `Name()` inline `"gops_component"` (no constant). `Init` calls `agent.Listen`, logs only; `OnStop` empty; no profile config.
- **gorm (`cherryGORM`)** — `Name = "gorm_component"`; `NewComponent() *Component` allocates `ormMap`. `Init` reads node setting `db_id_list` (missing/empty warns, loads nothing) then profile `db` filtered by `db_id` (matched `enable=false` or open failure panics). Accessors `GetDb`/`GetDbMap`/`GetHashDb`; no shutdown hook.
- **mongo (`cherryMongo`)** — `Name = "mongo_component"`; `NewComponent() *Component` allocates `dbMap`; no shutdown hook; embeddable in custom components. `Init` reads node setting `mongo_id_list` (missing/empty warns) then profile `mongo` (`timeout` seconds, default `3`; matched `db_id` only, failure panics). Exported `CreateDatabase(...)` (3s floor); accessors mirror gorm.

## Pitfalls

- `ComponentBase.Name()` panics; always override. etcd `Name()` is `"discovery"`. Duplicate names panic; discovery components use the discovery registry, not `Register`.
- `gin.NewHttp` with empty address leaves nil `*HttpServer` (panics on use); `gin.NewHttpServer` returns `nil`.
- cron: `New(opts...)`/`Init(opts...)` resets global `_cron` and drops previous jobs; default specs need leading seconds; `Run()` blocks.
- data-config: shared singleton parsers/sources; reload matches registered `IConfig.Name()`; parse/`OnLoad` errors only warn; missing `data_config`/source/parser `clog.Fatalf`; `SourceRedis` panics if `subscribe_key` empty, and missing `data_config.redis` leaves nil `rdb`/`close` (`Stop()` can block on a nil channel); `SourceFile` watches `Write` by extension.
- etcd: `Init` `clog.Fatalf`s on missing `cluster.etcd`/client failure; `UpdateSetting` before a lease only updates locally; `OnStop` waits for `runLoop` only if `OnRunning` started it; self member is never removed by `RemoveMember`/watch DELETE; default `dial_timeout_second` is 1 in code (README says 3).
- gin: `Context.GetBody` returns `""` on a successful read (only returns data when `io.ReadAll` errors); `GetBool` accepts numeric strings only; `RecoveryWithZap`/`GinZap` not installed by default (add with `Use`); `Run()` calls controller `PreInit`/`Init` (direct `HttpServer` users must call `SetIApplication`); no `WithWriteTimeout`.
- gorm: panics on missing `db`, matched `enable=false`, or open failure; without `db_id_list` loads nothing silently; pools stay open. mongo: connection failure panics; timeouts in seconds with 3s floor; no shutdown hook.
- gops: only logs `agent.Listen` failures; `OnStop` is empty (agent lives until process exit); READMEs in `cron`/`data-config`/`gops` show removed cherry APIs (`cherry.RegisterComponent`, `cherry.Run`) — follow `AppBuilder.Register`.

## Cross-Module Checks

- `cherry/facade/component.go` (`IComponent`/`IComponentHandler`/`ComponentBase`) → re-verify all seven components (`Name()` overrides, `SetApp`/`App`, etcd's `ComponentDefault`).
- `cherry/facade/cluster.go` (`IDiscoveryComponent`/`IDiscovery`/`IMember`) or `cherry/net/discovery/component_default.go` / `cherry/net/proto` `Member` → check `components/etcd` (self guards, reconcile/sync, `cloneMember`, `/cherry/node/<nodeID>` key) and `cherry/net/discovery`.
- `cherry/profile` (`GetConfig`/`ProfileJSON`/`GetDuration`/`Path`) or `cherry/extend/*` (`Try`, `JoinPath`/`JudgePath`/`JudgeFile`, `NewLimit`) → check `data-config`, `etcd`, `gorm`, `mongo`, `gin`.
- Bump cherry → update all seven `go.mod` (or `ver.sh` + `go_mod.sh`), workspace `go.work` replace pin, build all modules.
- Change exported component APIs (gin `Context`/`HttpServer`/`BaseController`, data-config interfaces, gorm/mongo accessors) → check workspace consumers (root `go.mod` requires `components/data-config`, `components/gin`, `components/mongo`; usage in `internal/`, `nodes/web`, `nodes/ops`, `nodes/map`).
- Add/rename a module → update `go.work` (`use`/`replace`), `go_mod.sh`, `tag.sh`, root `README.md`, workspace root `go.mod` if consumed; tags `<dir>/vX.Y.Z`.
