# Solar Planner

A small Go web app ([chi](https://github.com/go-chi/chi)) with a charge planner, manual control, an overcurrent guard and an optional AI review
for a Growatt MOD 10K-TL3-XH, read and controlled over Modbus TCP through an RS485 serial server on the LAN.
The inverter's values are recorded locally, and the planner's measured history always comes from that recording.


## Pages

A sidebar links the pages (on narrow screens it becomes a bar at the top):

| Page | Shows |
| --- | --- |
| **Overview** (`/`) | The charge plan, chart, manual override and AI review |
| **Plan** (`/plan`) | The half-hour table, filterable to the next 12/24/48/72 h |
| **Prices** (`/prices`) | Electricity prices: spot, tariffs and the Carnot forecast |
| **Solar forecast** (`/solar`) | Solcast forecast against measured production |
| **Inverter** (`/inverter`) | The recorder's stored history of the battery, MPPT, PV, grid and load values, one graph per card ("No data" when nothing was recorded for it) |
| **Inverter → Settings** (`/inverter/settings`) | Every holding register the Growatt protocol (v1.39) documents for the MOD TL3-XH, read and written directly over Modbus (`internal/growatt/settings.go`): the time-of-use periods, the battery-first/grid-first settings, power and export limits, battery, backup output, clock and device information. Grid-code protection limits and the Modbus address/baud rate are shown read-only. Writes follow the MQTT rules: refused with `CONTROL_ENABLED=false` and while the guard is tripped, and for the planner's settings and time-of-use periods while automatic control, an override or an AI plan runs; every write is logged. The **Raw data** tab dumps all holding and input register ranges with the protocol's names (filterable, pausable, downloadable as JSON). Both tabs are live over a WebSocket (`/api/inverter/settings/live`, `/api/inverter/registers/live`): while a page is open the web server reads the inverter every 5 s (settings) or 10 s (registers), once for all open pages, and right after a write. A field the user has focused or edited keeps their draft until it is saved or cancelled |
| **Log** (`/log`) | What the planner did, the guard state, and what it expects to do next |
| **Health** (`/health`) | Scheduled jobs: last run and outcome. The sidebar dot turns yellow/red when a job is late or failed |
| **Settings** (`/settings`) | Planner settings first, then one card per service (Inverter, Solcast, Carnot, AI, …) |

Cards use the full width of the page (everything right of the sidebar). Charts are React/Recharts
components built from `web/` and embedded in the binary.

## Manual control, guard and AI review

The sidebar, directly above **Overview**, has a **Manual override** control: `Charge`, `Hold`,
`Load first` (and `Grid first` when enabled), with an expiry or "until cleared". A manual mode is
kept by the plan job every half hour until it expires or you press **Release / Auto**. Control
precedence is:

**Guard > Manual > AI plan > automatic plan**

The **overcurrent guard** (Settings → Planner → Protection) trips above a configurable watt limit
and releases with hysteresis. Its default action is `Load first`: stop grid charging and let the
battery help the load, which reduces the current on the fuse. `Hold` (no charge and no discharge)
and `Off` are also available. The guard is a software second line of defence, not a fuse; see the
in-app note about `35 A × 230 V × phases`.

The guard itself runs in the web process, but its tripped state is stored in the shared
database (table `guard_state`), so the cron jobs (apply-plan, plan-check) and every other writer
skip their inverter writes while it is tripped. If that state can't be read they treat the guard as
tripped. While tripped the guard re-checks its action every 10 s and writes only what differs, so
a write that slipped in is undone; after a web restart it comes back tripped and releases through the
normal release delay.

Grid charging is also kept below the guard limit up front. The inverter draws about
`guard_charge_factor` (default 1.2) kW from the grid per kW of nominal charge power, and
`guard_margin_w` (default 500 W) is kept free below `guard_limit_w`. With the guard enabled, the
planner and automatic control therefore cap the Battery first charge rate to the highest 10 % step
where `load + rate × inverter kW × factor` fits under `limit − margin`. The load is the plan
slot's expected load or, in control, the larger of that and the measured `total/load_power`; PV is
ignored. This applies to the plan, manual charge, AI blocks and the car. When no rate fits, the half
hour is a hold instead of grid charging: a hold also stops charging from PV, so the battery
neither charges nor discharges in such a slot, and the plan models it that way.

The **AI review** (Settings → AI) sends the plan to DeepSeek or Claude. The suggestion is validated
against the plan horizon, the 8-slot limit, `MaxChargeRate` and `MaxStopCharge`; it only changes anything when you
press **Use this plan**. An applied AI plan is treated as complete: periods it does not cover are
**Load first**, so it is not mixed with the optimiser's automatic charging. **Revert** is the normal
Release override button.

## How control works

The app steers the inverter through work mode slot 1 (time-of-use period 1) only. Slot 1 holds what
the plan runs now: its mode, from where that run starts to where it ends (e.g. Battery first
01:00–04:59), cut at midnight because the inverter takes no window across it. Slot 1 changes only
when the mode running now changes, when a rebuilt plan (the 14:00 plan run, a drift replan) ends the
run at another time, when an override starts or ends, and at midnight. Slots 2–8 are yours: the app
never writes them and they stay editable on the Inverter settings page while it controls the
inverter. The inverter runs the first enabled slot that covers the time of day, so slot 1 outranks
them while it is on, and a slot of yours runs when slot 1 is off (the plan's Load first). The
charge rate, stop charge and grid charge switch are inverter-wide, so the planner's values apply
to your Battery first slots too.

- **Load first** is the inverter's default and needs no slot.
- **Battery first**: the slot runs with the configured charge rate and stop charge. For **Hold**,
  grid charging is switched off and the stop charge is below the current battery level, so the
  battery neither charges from the grid nor discharges.
- **Grid first**: the slot runs with the grid-first discharge rate and stop level.

The charge rate, stop charge and grid charge switch are inverter-wide, so they can't be set ahead
for every slot: apply-plan sets them every minute for the half hour running now (charging and
holding share a Battery first slot). The same run puts back a slot that was changed on the inverter.
The overcurrent guard, the battery floor and car charging change only the current half hour: Load
first turns slot 1 off, and another mode takes slot 1's window, or slot 1 for the half hour when the
plan runs Load first. While the guard is tripped slot 1 holds only the guard's half hour; when the
guard wants Load first and a slot of yours runs another mode now, slot 1 holds Load first for the
half hour, so the guard wins without changing your slot. Slot 1 stays on the inverter when the app
stops and repeats every day until it runs again; turning automatic control off turns it off.

Writes are serialised: a slot is turned off before its mode/window changes, then turned back on,
so the inverter never runs a half-written slot. The app reads and writes the inverter's registers
over Modbus TCP (`internal/growatt`), through the serial server entered under Settings → Connection.

**While the car charges** the battery does what **Settings → Car → Chargers → While the car charges**
says. The charger is assumed to sit before the inverter, so the battery never feeds the car and the
inverter's load reading doesn't include it.

- **Hold battery** (default): every inverter write runs Battery first as a hold, so the battery
  neither charges from the grid nor discharges.
- **Do nothing**: the battery follows its plan, override or AI plan, and can charge at the same time
  as the car. House, car and battery together stay 10 A below the fuse
  (`(fuse − 10 A) × voltage × phases`, the fields on the Overcurrent guard card, whether or not the
  guard is on; an enabled guard's own limit applies too). The car counts at its full power, also when
  its charge speed is set lower: the battery charges as fast as what is left allows, in 10 % steps, or
  waits. The guard itself only measures what the inverter sees, so it doesn't see the car.

The app runs the charger's sessions itself (it authorizes a plugged-in car in the planned or
manually started windows and pauses a self-started charge the plan will charge cheaper later); the
overcurrent guard keeps priority, and a stopped charge resumes normal control (the plan, an
override, or the inverter default).

The Overview page shows the battery plan and the car plan separately.

The planner's **Maximum charge power (%)** setting caps every Battery first rate, including manual
Charge and accepted AI suggestions. It is a power cap, not a stop-SOC cap.

## Electricity prices (Energi Data Service, DK1/DK2, Cerius by default)

This is my own Go version of the approach used by the Home Assistant integration
[MTrab/energidataservice](https://github.com/MTrab/energidataservice). It uses the public API at
`api.energidataservice.dk`, which needs no key:

- **Spot**: `DayAheadPrices` for the chosen price area (`DK1` west / `DK2` east of Storebælt, picked on the
  Energi Data Service card under Settings, else `PRICE_AREA`, default `DK2`), in 15-minute steps, using
  the `DayAheadPriceDKK` column. Spot prices and Carnot forecasts are cached per area, so switching area
  fetches the new one right away.
- **Grid tariff**: `DatahubPricelist` for the chosen grid operator, charge type `D03`, priced per local
  hour. Lines valid on the same date are added together. The operator is picked in a dropdown on the
  Energi Data Service card under Settings (default Cerius, GLN `5790000705184`, codes `30TR_C_ET`
  Nettarif C and `30RE_C_ET` rebate). The list of operators, GLNs and charge codes (Radius, RAH, N1,
  TREFOR El-net, …) is MTrab's `chargeowners.py`, kept in `internal/prices/chargeowners.go`. Tariffs
  are cached per GLN, so switching operator fetches the new one's tariffs right away. When no tariff
  of the chosen operator is valid now (expired rows, or charge codes that match nothing), the
  `fetch-prices` job fails with "no net tariff", the Prices page warns that prices lack the net
  tariff, and the fetch is retried every 3 h instead of on every job run.
- **Taxes and system tariffs**: `DatahubPricelist` for Energinet (GLN `5790000432752`), Notes
  `Elafgift`, `Systemtarif` and `Transmissions nettarif`.

```
total kr/kWh = (spot/1000 + grid tariff[hour] + Elafgift + Systemtarif + Transmissions nettarif + markup) × (1 + VAT)
```

The page only reads from the database cache (tables `spot_price`, `tariff` and `price_fetch_log`).
A background job fills it:

- Spot prices are fetched when today's are missing, or after 13:00 when tomorrow's are missing. Failed
  attempts are retried after 15 minutes.
- Tariffs are refreshed once a day per grid operator (failures are retried after 5 min).
- Requests are spaced at least 61 s apart, because the API allows about 1 call per minute
  (`totalcalls: 1` in the response headers) and answers 429 to anything faster.

## Solar forecast (Solcast)

When a Solcast API key is entered under **Settings → the service card**, a background job fetches the 7-day forecast for the Solcast rooftop site
and saves it in the database:

- `forecast`: one row per 30-minute period with `pv_estimate` (P50), `pv_estimate10` and `pv_estimate90`,
  all in kW. A newer fetch overwrites the same period. Past periods are kept, so the totals for today still
  include the morning.
- `fetch_log`: one row per API call, recording when it ran and whether it succeeded.

- `actual`: measured PV production from the local recording (`total/pv_power`, 30-minute mean), keyed by
  the same period end as the forecast. On first start it fills in the last 30 days (as far back as the
  recording goes), then updates every 15 minutes. These calls don't touch the Solcast limit.

A free hobbyist account allows 10 calls per UTC day. The app fetches at most every `SOLCAST_REFRESH`
(default 3 h) and at most `SOLCAST_DAILY_LIMIT` times per UTC day (default 8). The schedule is
read from `fetch_log`, so restarting the app doesn't use extra calls. The `fetch-solcast` job itself
runs every 3 h, at 01, 04, 07, 10, 13, 16, 19 and 22 local time: 8 runs per UTC day, so with a lower
`SOLCAST_DAILY_LIMIT`, or after a manual `-force` call, the last runs of the UTC day are refused. Saving a
working key also runs it once (unless the integration is disabled or backing off after failures), and a
failed call is retried at the next slot. The exception is HTTP 429 (the key's daily quota is used up,
for example by another client on the same key): the run that got it shows as failed, but no further call
is made with that key, not even with `-force`, until the next UTC midnight (01:00 or 02:00 Danish time),
and those runs show as skipped. A 429 does not count towards auto-disabling Solcast, and saving a
different key is not held back by the old key's 429. Setting `SOLCAST_REFRESH` above 3 h skips slots; below 3 h it has
no effect. On the spring DST day the 04:00 run comes only 2 h after the 01:00 one and is skipped.

The **Solar forecast** page shows today's forecast against what has actually been produced. The chart
covers yesterday, today and tomorrow: forecast bars with the P90 band, and the actual production as a
line. The table covers 7 days back and 7 days ahead, with forecast, actual, and the % difference over the
half-hours that have both.

## Charge planner

The planner suggests a work mode for every 30 minutes until the first midnight after 48 hours. The plan is built once a day,
at 14:00 when tomorrow's spot prices are in, so it only needs the Carnot forecast for the hours
after them. The drift check rebuilds it in between when the battery turns out to be more than *Replan when
the battery is more than (%)* away from where the plan expected it (10 points by default). With an
applied AI plan every plan run makes one AI model call: one at 14:00, and one per drift replan. With **Automatic control** off the plan only suggests; with it on, the plan's current mode
goes into the inverter's work mode slot 1 (see How control works) and a separate job keeps the current
half hour's settings in step with the stored plan every minute (a manual override or accepted AI plan
takes priority). The modes are:

- **Load first**: PV covers the load, then charges the battery, then exports. The battery covers the
  load down to the minimum level.
- **Battery first**: charges from PV first, then from the grid, at the *Battery first charge rate* until
  the *stop charge* level. The battery doesn't discharge in this mode. If the battery is already above the
  stop level, the mode just holds the charge.
- **Grid first** (only when enabled): discharges to the grid at the discharge rate down to the stop level.

The inputs per slot are:

- buy price (the full price incl. Cerius, afgifter and moms);
- sell price (spot minus the sell fee);
- the Solcast P50 PV forecast;
- expected consumption: the average of `total/load_power` over the last 14 days by time of day, cached
  in the `load_history` table;
- the inverter's current battery level.

[evcc's optimizer](https://github.com/evcc-io/optimizer) (MIT) finds the cheapest schedule from them. It is
a separate container that `docker compose` starts; it runs locally, needs no evcc installation, account or
sponsorship, and is reached at `OPTIMIZER_URL`. Energy left at the end is valued at the 25th percentile buy
price. `internal/planner/optimizer.go` turns its energy flows into a mode for every half hour:

| The schedule | Inverter |
| --- | --- |
| charges more than the solar surplus | Battery first, at the 10 % rate step that carries it, up to the level the charging ends at |
| buys although the battery has energy | hold (Battery first without charging) |
| sells from the battery | Grid first, when allowed: full power, down to the minimum battery level |
| anything else | Load first |

The rate never exceeds `MaxChargeRate` or what the fuse carries, and the level never `MaxStopCharge`, except
during the daily full charge.

**Daily full charge** (off by default) fills the battery to 100 % every day from a fixed time, 04:00 unless
changed, whatever the prices. It runs at the highest rate until the battery is full, and the optimizer
plans the rest of the day around it. The overcurrent guard and car charging still come first. It also runs in
summer, when a full battery in the morning leaves less room for solar.

When the optimizer can't be reached, the stored plan stays in use and `plan-check` tries again every
15 minutes. Once no plan covers the current half hour, control runs Load first (or the manual override) and
`apply-plan` fails on the **Health** page until there is a plan again.

The settings are edited under **Settings** and stored in `planner_settings`. They include the battery capacity
(**25 kWh**), the inverter power (**10 kW**, which also caps how fast the battery charges and
discharges, so 80 % ≈ 8 kW), the maximum charge power (`MaxChargeRate`, default 80 %) and maximum stop charge
(`MaxStopCharge`, default 90 %), minimum
battery level, round-trip efficiency and sell fee. Grid first
can be switched on or off. The plan ends at the first midnight at least 48 hours on, or at the last published or forecast price; an end in the evening would empty the battery before the expensive hours are over. Cars are charged within the first 48 hours. Tomorrow's prices arrive around 13:00.
The **Plan** page shows the half-hour table, filterable to the next 12, 24, 48 or 72 hours; the default is 24.
Its subtitle reflects the control state: the plan automatic control applies, an active override, or
automatic control being off.
The charge-planner chart on Overview runs from midnight today to the end of the plan (and
at least all of tomorrow). It opens on the plan, from three hours before now; drag it to see earlier today and
double-click to go back.

Every plan run, control write, override, guard trip/release and AI review is recorded in the
`activity` table and shown on **Log**, together with the expected next blocks and the next plan
run.

Repeating failures are logged once, not per retry. A failing guard action (retried every 10 s) and a failing
car apply (every 30 s) log the first failure, then at most one reminder every 10 minutes, and one row
when it works again, however the error text varies. The charger is logged under the `car` kind: connection
lost (reminder every 30 minutes) and restored, charger state changes (connected, charging, finished,
offline), plus the car's connect and disconnect and the charging
start/stop. The car loop keeps the status fresh even when the inverter is not set up. Long error
texts (such as a proxy's HTML error page) are shortened.

## Live values

The **app sidebar** shows the inverter's live values on every page: inverter mode, state of charge, battery,
PV, grid and load power, Battery first charge rate and stop charge. The live/connecting/error badge is in
the sidebar's “Inverter” panel. The badge shows **live** (green), connecting (yellow), error (red, hover
for the reason) or not connected (grey; values go grey too).

The values come from the **recorder**, which is the only process that talks to the inverter: it
serves its readings as they happen on a small WebSocket (`internal/recorder` `Stream`,
`RECORDER_LISTEN`), and the web process's hub (`internal/live`) is its only client — so the live
values cost one Modbus poll, not one per process.

- The hub connects to the recorder's stream only while a page is open, and closes 30 s after the
  last one. It reconnects with backoff (2 s up to 1 min).
- The browser connects to `/live` and gets a snapshot of the latest values, then batched changes once
  a second. Pages from other origins are refused. The recorder sends the five recorded metrics
  (PV, load, grid and battery power, state of charge) plus the per-phase grid voltages; anything
  else (inverter mode) comes from the status the overview already reads over HTTP.
- The badge follows the recorder's source state: live (recording), connecting (feed stalled),
  off (nothing configured yet), error (with the reason).

Behind a reverse proxy, forward WebSocket upgrades for `/live`.

## MQTT

**Settings → Connection → MQTT** connects the web process to a broker you already run (e.g. Home
Assistant's Mosquitto): `host`, `host:port` (default 1883), or a `mqtt://`, `mqtts://` (8883), `ws://`
or `wss://` URL, with an optional username and password. An empty broker turns MQTT off. The topics
live under the **topic prefix** (default `solar_planner`).

| Topic | Values |
| --- | --- |
| `<prefix>/status` | `online` / `offline` (last will) |
| `<prefix>/total/…/state`, `inverter_1/…/state`, `battery_1/…/state` | every live value the recorder streams, as it arrives (at most once a second) |
| `<prefix>/inverter_1/<setting>/state` | `battery_first_charge_rate`, `battery_first_stop_charge`, `battery_first_grid_charge`, `grid_first_discharge_rate`, `grid_first_stop_discharge`, `work_mode_slot_<1–8>_{enabled,priority,start,end}` (the planner uses slot 1; the rest are yours), and `device_mode` (read every 10–20 s) |
| `<prefix>/growatt/<id>/state` | every other setting of **Inverter → Settings** (`internal/growatt/settings.go`, ids such as `export_limit`, `export_limit_rate`, `active_power_rate`, `eps`, `bat_temp_charge_low`, `clock`, `serial`, `vac_low_1`): numbers in their unit, options by label (e.g. `CT`), switches `ON`/`OFF`, the clock as `YYYY-MM-DD HH:MM:SS`. Read once a minute while the broker is connected, and right after any write |
| `<prefix>/planner/auto_control/state` | `ON` / `OFF` |
| `<prefix>/planner/override_mode/state` | `auto`, `charge`, `hold`, `load_first`, `grid_first` or `ai` |
| `<prefix>/planner/override_until/state`, `override_duration/state` | the override's end (RFC 3339, `None` = until cleared); minutes a new MQTT override lasts |
| `<prefix>/planner/mode`, `mode_until`, `next_mode`, `next_mode_start`, `expected_soc`, `plan_cost`, `plan_saving`, `plan_created` (`/state`) | the plan's current and next block, the battery level expected at the end of this half hour, the plan's cost and saving (kr) |
| `<prefix>/planner/guard_tripped/state`, `car_charging/state` | `ON` / `OFF` |
| `<prefix>/prices/current/state` | the full buy price now, kr/kWh |
| `<prefix>/planner/last_command/state` | the outcome of the last command |

Every state is retained, and sent again after a reconnect. Commands go to the same topic with
`/set` instead of `/state`:

- `planner/auto_control/set` `ON`/`OFF`: the Automatic control card.
- `planner/override_mode/set` `charge`, `hold`, `load_first`, `grid_first`, or `auto` to release: the
  sidebar's Manual override, lasting `planner/override_duration/set` minutes (0 = until cleared, the
  default after a restart).
- `inverter_1/<setting>/set`, only with **Accept inverter setting changes** on: percentages 0–100
  (the stop charge at least 15, the lowest the inverter accepts), `Enabled`/`Disabled`, `true`/`false`,
  `Load first`/`Battery first`/`Grid first`, `HH:MM`.
- `growatt/<id>/set`, also only with **Accept inverter setting changes** on: a number within the
  setting's range, an option's label (or number), `ON`/`OFF`; `growatt/clock_sync/set` `now` sets the
  inverter's clock. The read-only settings (device information, Modbus address and baud rate, the grid
  code's limits) and the ones the page asks to confirm (inverter/battery on-off, power factor and its
  mode, reactive power, PV input mode, battery type, the lead-acid voltages) are published but never
  written over MQTT.

Commands follow the page's rules: refused while an AI plan is applied, inverter writes refused while
the overcurrent guard is tripped, and the settings the planner manages (the five inverter-wide
charge/discharge settings and the work mode slots) refused while automatic control or an override is on,
because the next control run would undo them. A rejected
command is logged on **Log** (kind `mqtt`) and in `last_command`. A *retained* `/set` message is
ignored when the app (re)connects, so a stale command left on the broker is never replayed.

With **Home Assistant discovery** on, every entity is announced under the discovery prefix (default
`homeassistant`) as one *Solar Planner* device: sensors for the live values (typed from their unit),
a switch, selects and numbers for the commands, and the inverter settings as numbers, selects,
switches and texts (read-only sensors while inverter writes are off). The `growatt/…` settings are
the same, with a **Set the inverter clock** button; the read-only and confirm-first ones are always
diagnostic sensors. The configs are sent again
when Home Assistant comes online (`homeassistant/status`). Changing the prefix leaves the old
prefix's retained messages on the broker; clear them there.

The live values reach MQTT through the same recorder stream as the pages, so with a broker set the
web process keeps that stream open. Planning appliances (a washing machine started at the cheapest
hours) is meant to build on these topics later.

## Spot price forecast (Carnot)

With a Carnot API key and the account's e-mail (carnot.dk) entered under **Settings → the service card** (the key is tied to
the e-mail, which is sent as the `username` header, like the Home Assistant energidataservice integration does), the app fetches Carnot's machine-learning
forecast of the chosen area's (DK1/DK2) day-ahead spot price (hourly, 7 days ahead, DKK/MWh) every 3 hours. A failed fetch is
retried after 30 minutes. Forecasts are cached in the `spot_forecast` table and logged in `price_fetch_log`
as kind `forecast`.

Published Energi Data Service prices always take priority. Forecast hours are only used after the last
published price, and only for the card's **Forecast reach** (default 48 h, 1–168) past it. When
Energi Data Service publishes prices, the forecast hours they cover are deleted from `spot_forecast` (and a
later Carnot fetch does not bring them back), and if the stored plan priced any of those half hours from the
forecast, the `fetch-prices` run makes the plan again on the published prices. They're split into 15-minute intervals and
get the same Cerius tariff, afgifter, markup and moms. On the price chart they're drawn faded after a dashed
"forecast →" line, and the day stats are marked *(forecast)*. The charge planner reaches the midnight after 48 h with it, and ends at the last published price without it. It
shows a warning, and buy prices from the forecast are marked "≈".

## Integrations: disable and automatic backoff

Energi Data Service (spot prices and tariffs), Carnot, Solcast and the automatic AI
plan review each have an **Enabled** switch on the
Settings page (`POST /api/integrations/{name}` with `enabled=on|off`; the state
is `GET /api/integrations`, and the Overview payload carries it as
`Integrations`, the full list). A disabled integration gets no scheduled call:
its job shows as *skipped* on the Health card (with a red or amber dot and
"disabled automatically" / "disabled" next to it), the AI chat and review are
refused. Checks you start yourself when saving credentials still run.

Failures back off exponentially and then switch the integration off:

| failed attempts in a row | 1 | 2 | 3 | 4 | 5 | 6 | 7 | 8+ |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| wait before the next attempt | 1 min | 2 | 4 | 8 | 16 | 32 | 64 | 120 (cap) |

The **10th** failure in a row disables the integration automatically, writes one
`integration` row to the Log and shows a red alert on the Overview page. A
success resets the count. Only a real attempt counts: a fresh cache, a missing
key or a skip because of the backoff neither counts nor resets. The only way to
ignore the backoff is the `-force` flag of the `cmd/*` fetch commands; it never
overrides a disabled integration. Checks you start yourself (saving AI
credentials, the AI chat, a manual AI review) are not counted.

**Energi Data Service is judged by the spot price fetch alone.** Spot prices
fetched is a success, a real spot failure counts, and a fresh spot cache neither
counts nor resets, whatever the tariffs did. A tariff failure still fails the
job (it shows on the Health card) but is not counted, so a tariff outage cannot
switch spot prices off.

The app has no authentication of its own. The endpoints above change state, so
it must sit behind an authenticating reverse proxy. `POST /api/integrations/{name}`
also answers 403 to a request whose `Sec-Fetch-Site` header is neither `same-origin`
nor `none`. That check covers only this endpoint and only browsers that send
the header; the other state-changing endpoints have no cross-site check yet, so
the reverse proxy is what protects them.

Enabling an integration again (Settings, or the button on the Overview alert)
clears the failure count, the backoff and the automatic disable. The state is
stored in the `integration_state` table so the web server and the cron commands
share it.

**The inverter connection is excluded.** It carries the inverter writes and the overcurrent
guard; switching it off after a network blip would silently stop all control, so
it has no switch and no backoff.

## Connections (API keys)
Settings has one card per service: **Inverter**, **Solcast**, **Carnot**, **AI** and so on. Each
card saves only its own fields (stored in the database, table `app_settings`) and applies them immediately;
no restart is needed. Saving one card never clears another service's key. The app checks a card on
save (the inverter by reading it, the Solcast forecast or the AI model list) and reports the result there.

The AI card stores one provider at a time (`deepseek` or `claude`), the key, model and an optional
base URL. The plan is only sent when you press **Review plan with AI**; the review runs in the
background and the original plan stays until you explicitly apply the suggestion.

The **Inverter** card holds the one inverter connection: the **serial server** (an RS485-to-Ethernet
server in Modbus TCP gateway mode, `host[:port]`, port 502 by default) and the inverter's Modbus unit id
(1 by default). An empty address turns the inverter connection off: the jobs that need the inverter are
then skipped.

- It carries the *live values* and *every inverter write* (charge, hold, stop charge, work
  mode slots). The recorder reads the same inverter and stores the values in the database.
- The planner's measured history — PV, load, grid and the battery level — always comes from that
  recording.

When the recording has no battery level for the half hour in progress, `aggregator` stores the level
the app reads live every 15 minutes, so the SOC curve keeps going (see Data recording below).

Nothing is probed or fallen back to: an unreachable inverter or a recording with no data shows up as an
error instead of quietly switching paths.

Modbus TCP has no authentication or encryption: keep the serial server and the app on the LAN.

Upgrading: a settings row from an older version loses the fields of removed features (the inverter
source choice and every `sa_*` field, some of them passwords and API keys) on the first load; the
server writes the row back without them.

The app has no built-in password. Run it on localhost or behind a reverse proxy; anyone who can
open Settings can read the API keys.

### Charts

The charts are Recharts components in `web/`. Build them with
`npm --prefix web ci && npm --prefix web run build` before `go build`/`go run`; the bundle is
embedded from `web/dist` and served at `/assets/`. Docker builds it in a separate Node stage.

On the very first start (an empty database), the values from `SOLCAST_API_KEY`
and `SOLCAST_RESOURCE_ID` are copied in once if they're set. After that the page is the only place to
change them, and the environment variables are ignored.

## Cars

Cars are added under Settings → Car, each with a name, battery capacity,
charging power and ready-by time. The plan charges the default car through the
charger (see [Chargers](#chargers)). solar-planner doesn't talk to any car maker: a bridge sends the
car's state, using the car's number:

```sh
curl -X PUT http://localhost:8080/api/cars/1/state -d '{"soc": 63, "max_soc": 80}'
```

`soc`, `soc_at` and `max_soc` are optional. A car not heard from for 30 minutes
counts as having an unknown state of charge. The charger is only controlled
once the default car has reported.

### Several cars

Pick each car's charger under Settings → Car. From then on every car with a charger and a battery
capacity is planned, and **only one car charges at a time**:

- The car that must be ready first gets the cheapest window; no ready-by goes last. A charge that is
  running is never interrupted by the plan. In "charge now" mode the cars go one after another.
- A second car that starts by itself is paused until its turn. A charger without a car is never
  commanded, and while it charges no other car is started.
- A car that never reports its level (no bridge for its make) is assumed empty and given the time to
  reach 80 %. It stops by itself when full.
- Start and stop per car are on the Chargers card; starting one pauses the other. The API takes
  `POST /api/car/charge/start?charger=ID`.

Without any car on a charger, the default car is charged on whatever charger it is plugged into.

### Mercedes bridge

`cmd/mercedes-bridge` is its own image (`docker build --target
mercedes-bridge .`), one per car, using the unofficial API the Mercedes me app
uses. Set `SOLAR_PLANNER_URL` and `CAR_ID` (with Compose, in `.env`), start it with `docker compose --profile mercedes up -d`,
and sign in once:

```sh
docker compose --profile mercedes exec mercedes-bridge \
  mercedes-bridge login -vin YOURVIN -email you@example.com
```

Mercedes rotates the refresh token, so the bridge keeps the newest one in
SQLite on `/data`; don't keep it in a secret store. If Mercedes rejects it, the
bridge waits until you sign in again. (`MERCEDES_VIN`,
`MERCEDES_ACCESS_TOKEN` and `MERCEDES_REFRESH_TOKEN` can fill an empty volume
instead of `login`.)

Never run two bridges for one account: they log each other out.

### Skoda bridge

`cmd/skoda-bridge` is its own image (`docker build --target skoda-bridge .`),
one per car, using the official
[MyŠkoda Public API](https://public.api.connect.skoda-auto.cz/docs) (free, for
personal use). It reads the battery level and the charge limit and never writes
to the car.

1. In the MyŠkoda app (8.16 or newer, with Škoda Connect active), make an API key
   for the car: <https://go.skoda.eu/api-keys>. The app shows it once.
2. Add the car under Settings → Car.
3. Set `SKODA_API_KEY`, `SKODA_VIN`, `SOLAR_PLANNER_URL` and `CAR_ID` (with
   Compose, in `.env`, where the number is `SKODA_CAR_ID`), and start it with
   `docker compose --profile skoda up -d`.

It asks every 10 minutes (`POLL_INTERVAL`, 3m to 25m). Skoda allows 20 requests an
hour for each car, shared with every other tool that reads it.

Keys expire, and only you can renew them, in the app. The bridge's log warns daily
from 14 days before; after that the car shows as not heard from.

## Chargers

solar-planner doesn't talk to any charger maker either: a bridge connects the
chargers to it and carries out its commands: resume, pause and, for a charger
that can do it, a limit on the charge speed. The bridge
opens a WebSocket to `/api/chargers/bridge`, so it needs no port of its own for that;
the messages are described in `internal/charger/protocol.go`. Settings → Car →
Chargers shows what it reports, with start, stop and the charge speed. They work without an
inverter, a plan or a car set up. Without a bridge there is no charger control,
and if it goes quiet for 10 minutes the car is treated as not charging.

The charge speed is set by hand, in amps per phase, also with
`POST /api/car/limit?charger=ID&amps=10`. It stays until it is changed. The
plan doesn't know it and counts on the car's full power, so a car on a lower
speed gets less than planned.

**Charge with surplus** (the charging mode on the same card, or
`POST /api/car/mode/surplus`) charges only from solar power the house would
otherwise export. It needs the inverter's readings and a charger whose speed
can be set, but no plan, prices or car.

- The surplus is the export minus what the house battery discharges. The
  charger must sit on the grid side of the inverter's meter: behind it, the
  car's own draw would hide the surplus.
- A charge starts when the average of 5 minutes carries the charger's lowest
  speed (6 A on three phases: 4.1 kW) and stops when it no longer does, or
  after 5 minutes without readings. A charge and a pause last at least
  5 minutes. A short cloud is bridged at the lowest speed, from the grid.
- The speed follows the last minute's surplus, at most once a minute.
- **Allowed from the grid** (Settings → Car → Chargers, 0 to 3000 W)
  counts as surplus too: with 800 W a charge starts at 3.3 kW and buys up to
  800 W on average.
- The house battery isn't held, and the plan leaves the car out.
- The start button charges until it is stopped, at the speed set by hand; the
  stop button holds until the car is unplugged or the mode is chosen again.
  Leaving the mode returns the speed set by hand. A restart keeps all of it.
- Once a car has a charger of its own, chargers without a car are left alone.
- A charger that doesn't follow the speed three times in a row is stopped and
  tried again after 30 minutes. One that stops reporting is stopped after 5.

### Zaptec bridge

`cmd/zaptec-bridge` is its own image (`docker build --target zaptec-bridge .`).
It needs `SOLAR_PLANNER_URL`, `ZAPTEC_USERNAME`, `ZAPTEC_PASSWORD` and
`ZAPTEC_INSTALLATION_ID`; the account needs owner or service access to the
installation. With Compose, put the three `ZAPTEC_` values in `.env`:

```sh
docker compose --profile zaptec up -d --build
```

Run one bridge per installation. It keeps nothing on disk.

**Upgrading from a version with the Zaptec login in Settings:** start the bridge
with that login before upgrading; it retries until the new version accepts it.
The charging session history has been removed for now, and so is the Zaptec
on/off switch: to turn the charger off, stop the bridge (a switch you had off
does not carry over).

### Fox ESS bridge

`cmd/foxess-bridge` is its own image (`docker build --target foxess-bridge .`)
for Fox ESS wall chargers with OCPP: the L11P (three phases, 11 kW), the L07P
and the A series. The charger connects to the bridge, over OCPP 1.6J, not the
other way round. The OCPP part (`internal/ocpp`) knows nothing about Fox ESS.
It was built from the documentation and other projects' reports and tested
with a simulated charger, **not yet with a real one**.

**Check first that your charger has OCPP.** Two products are called L11P. The
"L MAX" has OCPP ([manual](https://www.fox-ess.com/Public/Uploads/uploadfile/files/20261009/ENLMAXManualV1.7.pdf));
the plain "L series" [datasheet of January 2026](https://www.fox-ess.com/Public/Uploads/uploadfile/files/20260214/ENLEVChargerDatasheetV1.320260121.pdf)
no longer lists it. If the FoxSwitch app has no *OCPP* entry in the charger's
menu, this bridge can't help.

**Passwords and TLS.** The bridge only starts with a list of charge point ids
and a password (HTTP Basic auth, OCPP's security profiles 1 and 2). Fox ESS
documents neither TLS nor a password for this charger. What is known:

- `wss://` with a host name and a path: used in other backends' guides for Fox
  ESS chargers ([1](http://splashrenewable.co.uk/guides/fox-ess),
  [2](https://intercom.help/eevee-mobility/en/articles/17737712-connection-guide-fox-ess)),
  not confirmed for the L11P. The TLS versions and accepted certificates are not documented.
- A password: the app has a *Security profile* field, but every guide found
  uses profile 0 (none) or 3 (a client certificate), and none shows a password
  field. **Expect that it may not work.**

| The charger can | Over the internet |
| --- | --- |
| `wss://` and a password | The bridge behind a TLS proxy, as below. |
| `wss://`, no password | A VPN between the sites is best. Otherwise `FOXESS_ALLOW_UNAUTHENTICATED=true` with `FOXESS_CHARGER_IDS` and a long random `FOXESS_PATH_PREFIX`. The path is then the only secret: TLS hides it on the way, but it is readable in the charger's app and in the proxy's access log (turn that off), and whoever has it can pose as the charger. They could show false states, and keep the real charger out once they got in while it was offline; they can't control it. |
| only `ws://` | Only through a VPN (for example WireGuard on the router at the charger). Without TLS anyone on the way can read the password and the path, and start or stop the charge. Never forward the port. |

On a LAN where every device is trusted, `FOXESS_ALLOW_UNAUTHENTICATED=true`
lets the bridge start without a password, or without the ids. **The port itself speaks
plain `ws://` and belongs on the LAN or behind the proxy, never directly on the internet.**

**Set it up:**

1. Put the settings in `.env`: `FOXESS_CHARGER_IDS` (the charger's serial
   number, in the same case, unless the app lets you enter another id),
   `FOXESS_OCPP_PASSWORD` (`openssl rand -hex 16`), and start it with
   `docker compose --profile foxess up -d --build`.
2. Over the internet, put a proxy in front that ends TLS and passes WebSockets
   on, and set `FOXESS_BIND=127.0.0.1`. With Caddy, `FOXESS_PATH_PREFIX=/ocpp` and this are enough:
   ```
   ocpp.example.com {
       reverse_proxy 127.0.0.1:8887
   }
   ```
   With nginx, also pass `Upgrade` and `Connection`, and `Authorization` if you
   use its own authentication; `proxy_read_timeout` must be above 30 s (the
   bridge pings every 25 s). Don't let the proxy strip the path, or leave the prefix empty.
3. In the FoxSwitch app, open the charger and its menu (⋮):
   - *OCPP*: the URL without the id, `wss://ocpp.example.com/ocpp` (on a LAN
     `ws://192.168.1.10:8887`), protocol 1.6 and not "auto" or 2.0.1 (its 2.0.1 has
     [faults Fox ESS has confirmed](https://github.com/lbbrhzn/ocpp/issues/2050)),
     security profile 2 with `wss://` and a password, 1 with `ws://` and a password, 0 without one.
   - The operating mode: OCPP. In the default mode the charger doesn't connect.
   - The charging mode: controlled. In "plug and charge" it starts by itself.
     No charging schedule.
   - Restart the charger.
4. The bridge logs "connected", or why it refused the connection.

| Env var | Default | |
| --- | --- | --- |
| `SOLAR_PLANNER_URL` | | Required (set by Compose) |
| `FOXESS_CHARGER_IDS` | | The charge point ids that may connect, comma-separated. Required |
| `FOXESS_OCPP_PASSWORD` | | 16 to 40 characters. Required |
| `FOXESS_ALLOW_UNAUTHENTICATED` | `false` | `true` starts without the ids or the password; what is set is still checked |
| `FOXESS_PATH_PREFIX` | | The path before the id, e.g. `/ocpp` |
| `FOXESS_ID_TAG` | `solar-planner` | The card number a start is made with. If the charger rejects every start, try the number of a card registered on it |
| `FOXESS_RFID_CARDS` | any | The RFID cards that may start a charge, comma-separated. **Empty accepts any card** |
| `FOXESS_MIN_A`, `FOXESS_MAX_A` | `6`, `16` | The range of the charge speed (`32` for the L07P) |
| `FOXESS_LISTEN_ADDR` | `:8887` | Listen address. With Compose use `FOXESS_BIND` and `FOXESS_PORT` |
| `CONTROL_ENABLED` | `true` | `false` only reads the charger |

**How it behaves:**

- Start and stop begin and end an OCPP transaction. They, and a speed limit,
  count as done only when the charger accepted them *and* then reported it:
  there are Fox ESS chargers that [accept a limit and ignore it](https://github.com/evcc-io/evcc/discussions/28130),
  which shows as an error here.
- A charge stopped with the button or a card at the charger isn't started again
  by the plan. Start it in the app, or plug in again.
- The plan leaves the charger alone while it is not connected. After the
  connection was lost, some Fox ESS chargers take
  [up to 20 minutes](https://github.com/lbbrhzn/ocpp/blob/main/docs/supported-devices.md) to come back.
- A second connection with an id that is already connected is refused as long as
  the first one answers a ping (within 5 s), and replaces it otherwise. So
  nobody can take over a connected charger, and a charger that lost its network gets back in.
- Failed attempts are answered late, and cut off when there are many. They never
  lock out the right password. `X-Forwarded-*` headers are ignored.
- The log and solar-planner never show the whole id, the path or the password.

## Data recording (local recorder)

The recorder (`recorder` command, the `solar-planner-recorder` Deployment) records the inverter's values locally.
It reads the inverter over Modbus TCP once a second (PV, load, grid and battery power and the battery level, stored
as the canonical `pv_w`, `load_w`, `grid_w`, `battery_w` and `soc_pct`, plus the three phase voltages as
`inverter_1/grid_voltage` and `inverter_1/grid_voltage_2`/`_3`) and serves those readings as they happen on a
small WebSocket (the live values on the pages, see [Live values](#live-values)). A failed read ends the session and
the recorder reconnects with backoff; a changed address under Settings takes effect within 30 s, without a restart.
History imported with SQL (see [Importing history](#importing-history)) can add other metrics. The settings card shows the number of recorded topics and, while a tier is kept forever, an estimate of how much the
recording grows per year. Everything on the card that needs a scan of the data (the spans, the estimated tier sizes
and the growth estimate) is measured by the recorder in its 10-minute maintenance pass and kept in the
`recorder_stats` row; `GET /api/recorder` reads only that row, so it stays cheap at any size. The byte
figures are estimates (16 B per full-resolution row, 40 B per minute row, the blob sizes for the archive), measured
over the last day and scaled to each tier's span so a pass never walks a whole tier. That assumes the last day is
representative: after a multi-year import the recent day holds dense live data for every topic while the imported
span holds sparser 10 s data for fewer topics, so the minute and archive estimates then overstate those tiers. Until the
first pass has finished they read "not measured yet".

It writes its own tables in the shared PostgreSQL database (only the recorder writes them; the web
process reads them), in batches every 5 s, one transaction per batch:

- `sample`: full resolution; a value is stored when it changed or 60 s after the last row.
- `minute`: 1-minute roll-ups (seconds with a value, mean, min, max).
- `archive`: every complete hour older than 1 h, per metric, delta-encoded and deflated, with the number of rows it
  holds (`-verify` checks it against the blob). `raw_block` / `raw_archive` are the same for register dumps of a future Modbus source.

Every 10 minutes it archives and then prunes. An hour whose rows differ from its archive's (a row missing, or a
value replaced at an archived timestamp) is re-encoded, so a late row is never lost to the archive. A pass normally
looks only at the hours at or since the previous pass's watermark (with one hour of overlap), plus a full
reconciliation of every hour still in `sample` once a day and after every start: a row that arrives inside the
overlap is healed on the next pass, and one that arrives much later (a clock jump) by the daily
reconciliation or the next start. A sample is written within 5 s of its own timestamp, so the overlap is generous
in normal operation. Under Settings → Data recording: `recent_days` (full resolution,
default 14, at least 1), `archive_days` and `minute_days` (0 = keep forever; both must be 0 or at least
`recent_days`: the minute tier is what the history reads). A full-resolution row is only deleted once its hour's archive holds every row of that hour.

The recorder's state on the settings card and on Health is one of: running (green), waiting (amber, no inverter
address entered yet, or connected and waiting for the first reading) or error (red, with the reason).

**History** always comes from the recorder: the planner's PV, load, grid and battery level are
half-hour means from the 1-minute roll-ups, and a half hour with under 70 % coverage is left out. A
half hour is served once it is complete (the PV actuals are requested up to the last completed half
hour); the 70 % rule only leaves out half hours with gaps, it does not decide when a half hour is
complete. A recording the recorder has not written to makes the history jobs fail
(visible on Health); there is no fallback to another source.

After a deploy, check the data itself, in the recorder's container (here the Compose stack's):

```sh
docker compose exec recorder recorder -verify -hours 24
```

It reads only the recorder's tables. Ordering is checked on the stored rows of each
metric, the `sample` rows and every archive blob as decoded, because the merged series `Samples` returns is always
sorted. It prints, per metric, the rows read, the newest timestamp and whether the window is continuous up to the end
of the last archived hour. It exits non-zero when a source has a backwards step or a duplicate timestamp, or an
archive row whose `n` differs from its blob; a missing hour is reported but is not an error (a quiet inverter).

### Importing history

The recorder starts with an empty recording, so the planner has no measured history from before it
was installed. The app has no built-in importer: older history (for example from a SolarAssistant
unit) is written straight into the recording's `minute` table with SQL.
[`import-from-solar-assistant.md`](import-from-solar-assistant.md) is a step-by-step guide meant to be
handed to an AI assistant: which tables and metric names to write, the units and signs, how to stay
clear of the live recording (`live_start`), and how to check the result.

The 30-minute tables (`actual`, `load_history`, `grid_history`, `soc_history`) are filled by
`aggregator`, whose normal windows are short on purpose (7–30 days), so they do not cover the
imported years on their own. Rebuild them over the imported range:

```sh
docker compose exec web aggregator -since 2024-01-01
```

`-since` is accepted for the aggregator only and takes a local `YYYY-MM-DD` or an RFC3339 instant.
It replaces the jobs' normal lower bounds; without it they keep their usual windows. Spot prices
are still backfilled no further than 30 days (that is fetch-prices' job, and EDS would be hundreds
of calls for the imported years), and a half hour the recorder cannot serve keeps whatever value
the tables already hold.

There is no container healthcheck for the recorder. To see that it works, read its log (`docker compose logs recorder`) and
Settings → Data recording (state, last reading, spans), and Health shows the same state.

## Run

```sh
cp .env.example .env   # optional settings; API keys are entered on the page
set -a; . ./.env; set +a
npm --prefix web ci && npm --prefix web run build   # builds web/dist (Recharts)
go run .
# open http://localhost:8080 and fill in Settings
```

## Docker image

The image is multi-stage: a Node stage builds the Recharts bundle, then the Go stage embeds it. It
holds the web server (the default command), the recorder and every job command in `cmd/`; every
process of an installation runs this one image with a different command.

### Docker Compose

For a self-hosted instance on one machine:

```sh
git clone <this repo> && cd solar-planner
cp .env.example .env      # optional: the compose file has working defaults
docker compose up -d --build
# open http://localhost:8080 and fill in Settings
```

That builds the image and starts PostgreSQL, the battery optimizer, the web server, the recorder, the
apply-plan loop and every scheduled job from `internal/app/jobs.go` (each job
runs its own command with `-loop`, see *Scheduled jobs*).
The `.env` file is passed into the containers (except `DATABASE_URL`, which is
for host runs; the containers connect through the `POSTGRES_*` parts), and the
credentials default to `solar` / `solar` / `solar`. The keys in `.env.example`
only seed an empty database; everything else — API keys included — is entered
on the Settings page afterwards. `WEB_PORT` moves the host port if 8080 is
taken.

Per-job logs: `docker compose logs -f fetch-prices` (any service name). Stop
with `docker compose down`; add `-v` to also delete the database volume.

The app has no authentication of its own: keep it on your LAN or behind an
authenticating reverse proxy. Note that Docker's published ports bypass host
firewalls such as ufw/firewalld — on a machine with a public address, set
`WEB_BIND=127.0.0.1` in `.env` and put a proxy in front of it.
`CONTROL_ENABLED=false` in `.env` makes an instance read-only towards the
house (see *Read-only instances*).

For local development on the host, `docker compose up -d db` starts only the
database, published on `127.0.0.1:${DB_PORT:-5432}` — `go run .` (see *Run*)
then connects to it after `POSTGRES_PASSWORD=solar` is uncommented in `.env`
and the file is sourced as *Run* describes, replacing the throwaway
`docker run postgres` container in the test instructions below (on a machine
where a test PostgreSQL already listens on 5432, start the compose one with
e.g. `DB_PORT=15432 docker compose up -d db` and set `POSTGRES_PORT=15432`).

### Database

Everything is in one PostgreSQL database: the settings, prices, forecasts, plan and history tables and
the recorder's tables. The connection is `DATABASE_URL`, or `POSTGRES_HOST`, `POSTGRES_PORT` (5432),
`POSTGRES_DB`, `POSTGRES_USER`, `POSTGRES_PASSWORD` and `POSTGRES_SSLMODE` (`disable`). The schema is
the migrations in [`internal/db/migrations`](internal/db/migrations), embedded in the binary: every
process applies the ones the database hasn't seen at start, under an advisory lock, so the web server
and the recorder can start together. A schema change is a new numbered file, never an edit of a
released one.

An installation from before PostgreSQL (`solar.db` and `raw.db`) is copied over once with
`migrate-sqlite`, into an empty database (it refuses one with rows unless `-truncate`; everything goes in
one transaction):

```sh
# with the old installation stopped: nothing may write the files
docker run --rm -v "$PWD/data:/sqlite:ro" -e DATABASE_URL='postgres://…' <image> \
    migrate-sqlite -db /sqlite/solar.db -raw /sqlite/raw.db
```

The tests that need a database create their own on the server `TEST_DATABASE_URL` points at (copies
of a migrated template database, see [`internal/dbtest`](internal/dbtest)); without it they are
skipped (and fail in CI). Any PostgreSQL server does, for example a throwaway container:

```sh
docker run -d --name solar-test-pg -e POSTGRES_USER=solar -e POSTGRES_PASSWORD=solar \
    -p 127.0.0.1:5432:5432 postgres:19-alpine
TEST_DATABASE_URL='postgres://solar:solar@localhost:5432/solar?sslmode=disable' go test ./...
```

### GitHub Actions

[`ci.yml`](.github/workflows/ci.yml) tests (Go against a `postgres:19-alpine` service, the recorder
with `-race`, the web typecheck and the web component tests, `npm --prefix web test`, Vitest + Testing
Library in jsdom), lints (golangci-lint, any finding fails), then builds the images. On master they are
pushed to the GitHub Container Registry: `ghcr.io/<owner>/solar-planner:<commit>` and `:latest`, and the
same for `ghcr.io/<owner>/solar-planner/mercedes-bridge`, `.../zaptec-bridge`, `.../foxess-bridge` and `.../skoda-bridge`; pull requests build
them without pushing. [`codeql.yml`](.github/workflows/codeql.yml) runs CodeQL on Go, TypeScript and
the workflows; [`dependency-scan.yml`](.github/workflows/dependency-scan.yml) runs govulncheck and
`npm audit` daily; Dependabot ([`.github/dependabot.yml`](.github/dependabot.yml)) opens the update
pull requests.

### Releases

Commits follow [Conventional Commits](https://www.conventionalcommits.org).
[release-please](https://github.com/googleapis/release-please) keeps a release pull request open with
the next version (`feat:` minor, `fix:`/`perf:` patch, a breaking change major) and its changelog
([`release-please-config.json`](release-please-config.json)). Merging it releases: the CI run of that
commit tags `vX.Y.Z`, creates the GitHub release and publishes the image it built for the commit, with
the release version (shown at the bottom of the sidebar), as `:X.Y.Z`; the bridge images get the same
tag. Nothing is built again for a release.

The web server can roll out with a surge: the old process keeps serving while the new one migrates
the database, so a migration must work with the previous release's code too. The guard, car and MQTT
loops run only in the process that holds a database lock, so never twice.

One-time setup on GitHub: under *Settings → Actions → General*, allow GitHub Actions to create pull
requests (release-please). Pull requests opened with the default token don't start CI; to have the
release PR checked, add a fine-grained token with *Contents* and *Pull requests* read/write as the
secret `RELEASE_PLEASE_TOKEN`. Turn on secret scanning and push protection under *Settings → Advanced
Security*.

### Read-only instances

`CONTROL_ENABLED=false` makes an instance read-only towards the house, for a staging or demo copy
next to the real one: every write to the inverter and the charger is refused, and the guard, car and
MQTT loops don't start; the planner and the pages work. For a second line of defence, point its
inverter connection at the `modbus-proxy` command instead of the serial server: it forwards register
reads to `MODBUS_UPSTREAM` and refuses every write with a Modbus exception, so no write reaches the
inverter's registers even at the protocol level. Its recorder can poll through the proxy too, at the
cost of a second reader on the RS485 bus. Give such an instance its own database and settings, and
not the real one's Solcast key: its calls count against the same daily limit.

### Adapters that take one connection

Every process that reads the inverter (the web server, the recorder, `apply-plan`) keeps its own
Modbus TCP connection. An adapter that answers one TCP client only (a Growatt Shine stick with
Modbus TCP firmware, some serial servers) then answers the first request after a save and stops
answering once the other processes connect. Put the `modbus-proxy` command in front of it with
`MODBUS_PROXY_WRITES=true`: it holds a single connection to `MODBUS_UPSTREAM`, forwards reads and
writes, and serialises the requests of every process. With Compose, set `MODBUS_UPSTREAM` in `.env`,
run `docker compose --profile modbus-proxy up -d` and enter `modbus-proxy` as the inverter's address
under *Settings → Connections*; the Compose service forwards writes unless `CONTROL_ENABLED` is
false.

## Scheduled jobs

Each job is a command in `cmd/` and a row in the job list (`internal/app/jobs.go`) with a cron
spec in the display time zone. A job runs either fired by a cron scheduler with `-scheduled`, or as
its own long-running process with `-loop`, which runs it at every time of its spec until it is
stopped; the Compose stack runs every job that way (`TestComposeRunsEveryJob` keeps
`docker-compose.yml` equal to the job list), and `apply-plan`, which runs every minute, is best run
that way anywhere. A scheduler's runs should never overlap or be retried: the job runs again at its
next time anyway. `apply-plan`'s inverter writes and the web server's (guard, override, car, MQTT)
are serialised by a PostgreSQL advisory lock.

| Job / command | Schedule | Does |
| --- | --- | --- |
| `fetch-prices` | every 15 min | DK1/DK2 spot prices and grid operator/Energinet tariffs from Energi Data Service |
| `fetch-carnot` | every 30 min | Carnot spot price forecast (7 days, hourly) |
| `fetch-solcast` | every 3 h (01, 04, 07, 10, 13, 16, 19, 22) | Solcast PV forecast (respects `SOLCAST_DAILY_LIMIT`, even with `-force`) |
| `aggregator` | every 15 min | Measured PV, consumption, grid and battery level (30 min means) from the local recorder. Where the recording has no battery level it stores the measured one. `-since 2024-01-01` rebuilds the four 30-minute tables from that day after a history import |
| `plan` | daily 14:00 | Builds the plan to the first midnight after 48 h from the current battery level, stores it and prints it. `-soc 55` (what-if, not stored), `-dry-run` (the stored plan and what control would write), `-json` |
| `plan-check` | every 15 min (at minutes 7/22/37/52) | Compares the measured battery level with the level the stored plan expected now; a difference above *Replan when the battery is more than (%)* builds a new plan (AI plan: replanned by the AI, otherwise by the optimiser). It also makes up for a failed `plan` run |
| `apply-plan` | every minute | Writes the stored plan's mode for the current half hour to the work-mode slot (a manual override or an AI plan takes priority) |

The jobs decide for themselves whether an API call is due, using the cached data, Solcast's daily limit
and when tomorrow's prices are expected. That keeps frequent runs cheap: a run with nothing to do is
recorded as *skipped*. `-force` fetches anyway. A failed run exits with status 1.

Starting and stopping a scheduled task is on the **Health** page (and
`POST /api/jobs/{name}/start`, `/stop`, `/run`). The flag is stored in the `job_state` table, so it
survives restarts. The scheduler keeps firing, but `-scheduled` (and `-loop`) skips the run, without a
record, while the job is stopped. **Run now** runs the job once in the background of the web server,
outside its scheduled times; so does a settings change that needs a new plan.

```sh
for c in fetch-prices fetch-carnot fetch-solcast aggregator plan; do go build -o bin/$c ./cmd/$c; done
set -a; . ./.env; set +a
./bin/fetch-prices && ./bin/plan
```

## Health

The **Health** page lists every job with its schedule, last run (time, scheduled or manual, duration), outcome
(ok / skipped / failed and the message) and last success. It also shows failures in the last 24 h, and each
job has **Run now**, **Stop** and **Start** buttons. The dot is red when the last run failed, yellow when the
job has never run or hasn't run for 3 × its interval, and grey when the job is stopped (a stopped job is
never late). The plan job turns yellow after 26 h, so one missed 14:00 run shows, and fetch-solcast after
4 h (one missed slot). Runs are stored in the `job_runs` table, keeping the latest 500 per job.

| Env var | Default | Description |
| --- | --- | --- |
| `RECORDER_ADDR` | `127.0.0.1:8081` | The recorder's live stream the web process reads values from (`recorder:8081` in the Compose stack) |
| `LISTEN_ADDR` | `:8080` | Listen address |
| `LOG_DEBUG` | (off) | Set to `1` to also log the routine every-minute runs that changed nothing (`apply-plan: ok … no change`); off, they are recorded for the health card but stay out of the log |
| `SOLCAST_API_KEY`, `SOLCAST_RESOURCE_ID` | (unset) | Only used to seed the service card on first start |
| `CARNOT_API_KEY`, `CARNOT_USER` | (unset) | Only used to seed the service card on first start |
| `SOLCAST_REFRESH` | `3h` | Minimum time between forecast calls |
| `SOLCAST_DAILY_LIMIT` | `8` | Maximum forecast calls per UTC day |
| `DATABASE_URL` | (unset) | The PostgreSQL database, e.g. `postgres://solar:…@db:5432/solar?sslmode=disable`. When unset it is built from `POSTGRES_HOST` (`localhost`), `POSTGRES_PORT` (`5432`), `POSTGRES_DB` (`solar`), `POSTGRES_USER` (`solar`), `POSTGRES_PASSWORD` and `POSTGRES_SSLMODE` (`disable`) |
| `CONTROL_ENABLED` | `true` | `false` makes the instance read-only towards the house (staging): inverter and charger writes are refused, and the guard, car and MQTT loops don't start |
| `OPTIMIZER_URL` | `http://localhost:7050` | evcc's optimizer, which makes the battery plan (`http://optimizer:7050` in the Compose stack) |
| `PRICES_ENABLED` | `true` | Fetch and show electricity prices |
| `PRICE_AREA` | `DK2` | Spot price area (DK1 = west of Storebælt, DK2 = east); used until an area is saved on the settings page, and must match the grid operator's area |
| `GRID_OPERATOR` | `Cerius` | Only used to seed the grid operator on first start; afterwards it's set on the settings page |
| `PRICE_SUPPLIER_MARKUP` | `0` | Supplier markup in kr/kWh excl. VAT |
| `PRICE_VAT` | `0.25` | VAT rate |
| `DISPLAY_TZ` | `Europe/Copenhagen` | Time zone for days and the chart |
| `TRUSTED_PROXIES` | loopback and the private ranges | Comma-separated IPs/CIDRs whose `X-Forwarded-For` is used for the request log |

## License

[MIT](LICENSE)
