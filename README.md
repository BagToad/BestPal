# Best Pal

Discord bot for the [r/GamerPals](https://www.reddit.com/r/GamerPals) community.
Join: [discord.gg/gamerpals](https://discord.gg/gamerpals)

Modular architecture: each feature lives in `internal/commands/modules/<name>`.
Single-guild by design. Operational settings are edited live with `/config` and
stored per-guild in the database; secrets and bootstrap values come from the
environment (see `config.example.yaml`).

## Slash Commands

### Public (Everyone)
| Command | Description |
|---------|-------------|
| `/ping` | Bot health check |
| `/help` | List available commands |
| `/intro` | Find a user's intro forum post |
| `/game-thread` | Autocomplete search for LFG game threads |
| `/lfg now` | Mark yourself as "Looking NOW" inside an LFG thread |
| `/score` | See what someone has (optional `collection`, e.g. `Holiday 2026`) |
| `/give` | Offer a general thing you own to another member. They have 10 minutes to accept. |
| `/leaderboard` | See who has the most of something (optional `collection`) |
| `/things` | Pull 3 random things out of the hat (optional `collection`) |
| `/advent` | See your Advent Calendar set progress (`detailed: true` for your full inventory) |
| `/advent-leaderboard` | Advent Calendar standings (points stay secret until the event ends), Top Dud Collector and server totals |
| `/trade` | Build an Advent Calendar trade offer in a private form (pick a player, up to 3 set pieces per side), then post it publicly |
| `/bucket` | Check a trick-or-treat bucket (candy, souvenirs, buffs) |
| `/candy-leaderboard` | See who has the most candy and souvenirs |
| `/coinflip` | Flip a coin: 🫃 or 🫄 |
| `/squad join` / `leave` | Pick your games and join the squad queue, or leave your squad |
| `/trivia` | Create or choose a named trivia game and post or queue a question |
| `/trivia-end` | Choose one of your active trivia games to end |
| `/trivia-leaderboard` | View or post an active game's points leaderboard |
| `/trivia-queue` | Review, edit, or cancel queued questions |

### Moderator (Ban Members Permission)
| Command | Description |
|---------|-------------|
| `/say` | Send an anonymous message to a channel |
| `/candy add` / `/candy remove` | Add or remove trick-or-treat candies in someone's bucket (never below zero) |
| `/candy-export` | Export everyone's candy, souvenirs, buffs/debuffs and trick-or-treat stats as a CSV (one row per person) |
| `/advent-admin` | Advent Calendar: `setup-panel` (Manage Server), `grant-door`, `drop-bonus`, `adjust-item`, `debug-advance-day` / `debug-reset` (Administrator) |
| `/advent-export` | Export Advent Calendar standings, sets, duds and door/trade stats as a CSV |
| `/schedulesay` | Schedule an anonymous message |
| `/listscheduledsays` | List next scheduled messages |
| `/cancelscheduledsay` | Cancel a scheduled message by ID |
| `/lfg setup-find-a-thread` | Set up the LFG find-a-thread panel |
| `/lfg setup-looking-now` | Set up the "Looking NOW" feed channel |
| `/lfg refresh-thread-cache` | Rebuild LFG thread cache (includes archived) |
| `/userstats` | Show server member statistics |
| `/search` | Search server messages (Discord search API) and export result pages as a CSV spreadsheet; `page_start`/`page_end` pick a page range (25 results/page) |
| `/managethings grant` / `/take` | Grant or take things without spending your own |
| `/managethings rename` / `wipe` | Rename or wipe a thing for everyone |
| `/vending-bonus` | Confirm a bonus coin grant with a reason, if enabled by an administrator |
| `/vending manage` | Open **Modifiers** to add, edit or delete reusable restock prompts for Lilly |
| `/squad-admin` | Squads: `status`, `dryrun`, `run-now`, `user`, `create`, `add`, `remove`, `delete`, `queue-remove`, `refresh-permissions`, `intro-backfill` |

### Administrator (Administrator Permission)
| Command | Description |
|---------|-------------|
| `/prune-inactive` | Remove users with no roles (dry-run by default) |
| `/prune-forum` | Scan a forum for threads whose starter post was deleted (dry-run by default) |
| `/spawn-bowl` | Put out a trick-or-treat candy bowl now (Manage Server) |
| `/reset-bowl` | Refill and reopen a candy bowl by message ID or link (Manage Server) |
| `/debug-empty-bowl` | Debug: drain an active candy bowl, logging grabs like real players. `mode`: empty now so TRICK! shows (default), or leave the last treat to grab yourself (Administrator) |
| `/vending manage` | Set up Lilly's Pad, adjust shelves and wallets, review deliveries or mark the machine out of order |
| `/vending propose` | Start or resume the next restock, just like **Next delivery** in `/vending manage` |

### Moderator (requires Ban Members)
| Command | Description |
|---------|-------------|
| `/config` | Open the server configuration panel (edit channels, roles, features) |
| `/squad-post` | Post a standalone Join a squad invitation in the current channel |

### Super-Admin (DM Only; IDs listed in `config.yaml`)
| Command | Description |
|---------|-------------|
| `/refresh-igdb` | Force rotate the IGDB API token (normally refreshed automatically) |

### Service / Background Modules (No direct slash commands)
| Module | Purpose |
|--------|---------|
| `welcome` | Scheduled member welcome tasks |
| `say` | Dispatch scheduled anonymous messages |

## Trivia

Run `/trivia` to choose an active game or open a named individual or team
lobby. Each game keeps its own players, points and question queue.
Games accept up to 50 players, including players added by the host.
Older games keep their saved rosters and scores. If an older roster is larger,
question posts mention at most 50 players and display a notice.
Posting another question while one is open queues it. Queued questions
post in order after the previous results, even after a bot restart.
Their timers start when they post. Durations include 12 hours.

If Discord rejects a question, the host can use **Edit Question** or
**Cancel Question** in the lobby. Reopening `/trivia` also restores the
rejected question. Cancelling it lets the queue continue.

Run `/trivia-queue` to choose a game and review its queued questions.
Select a question to edit its text, images, options, correct answers or timer.
Saving preserves its queue position. Questions that are already posting
or open cannot be edited.

Each correct individual answer earns 1 point. Teams submit one collective
answer: the most common complete ballot among members who voted. A correct
team answer earns 1 point, regardless of team size. An internal tie picks
randomly among the tied ballots once. Results identify random tie-breaks.

Players cannot join a team that already has at least 2 more members than
another team. The host can close enrollment or use **Manage Teams** to add
or move members, overriding these limits. Votes follow current team
membership until the question closes.

Joining a team, clicking **Join Game**, or voting in an individual game
subscribes that player to an @mention on each later question post in that game.
The mentions and question appear in the same message.
Hosts can view points privately and choose **Post Leaderboard** to share them.
Game lobbies and open questions are pinned automatically. The bot needs
**Pin Messages** to pin and unpin them, and **Read Message History** to check
that open questions still exist. Ending a question unpins it.
Ending a game closes its current question, cancels its queue and unpins its lobby.
Deleted lobby messages stop being refreshed. Deleting an open question cancels
that round without awarding points or deleting its saved votes, so the queue can continue.

## Lilly's Pad

1. Run `/vending manage` as an administrator. Choose a panel channel and
   a separate private review channel. Give the bot permission to view both,
   send messages, embed links, attach files and read history.
2. Select **Next delivery** or run `/vending propose`. Lilly prepares the
   first draft. Use **Approve restock** to open the machine.
3. In **Settings**, choose a schedule (default Friday at 18:00 in
   `America/Chicago`), allowance, regular coin cap and restock rules. Chat
   history is off by default. Notify members before selecting any public
   channels for ideas. See [PRIVACY.md](PRIVACY.md).

Each rectangle is one unit. Pixel labels beside the shelf codes shrink
or wrap to fit. Letters and emoji use the same monochrome font. Some
joined emoji appear as separate symbols. Pick a thing to see the price
and confirm privately. If you cancel or the confirmation expires, you
can pick the same shelf again. Purchases go straight into `/score`,
not a separate collection.

The open panel loops for 32 seconds. Long names scroll one at a time
at 25 pixels per second. The first frame shows the full names when
autoplay is off. Closed panels and private previews stay still.
The weather follows the machine's time zone: snow from December,
rain from March, sunshine from June and falling leaves from September.

**My coins** shows your total balance privately, including bonus coins.
New machines add one coin a week and let players save up to three regular
coins. Existing machines keep their settings. Change the cap under
**Settings > Economy**. Optional moderator bonuses can exceed the cap.
They are spent first and expire at the next weekly top-up. Buy as often
as your balance and stock allow.

**Next delivery** and `/vending propose` open the same private editor.
Lilly starts a draft only if there isn't one. If she's already working
on it, the editor opens when she's done. Use **Edit A1** through
**Edit B3** to change a shelf. Reopening a shelf shows its last saved
values, not cancelled edits. **Empty a shelf** clears any slot in the
draft, including its pin and any weekly variant. You can clear all six
while editing, but at least one must be stocked to approve the order.
Use **Ask Lilly again** and confirm to replace the draft. To start
without Lilly, choose **Build manually** in `/vending manage`.

At the scheduled time the machine goes **Out of order**. Lilly replaces
any early preview with a fresh proposal. Each new proposal gets its own
admin message. Edits and approval update that message. Only the latest
proposal can be approved. Superseded posts lose their controls. **Reject**
leaves a short receipt, even for a failed proposal. Dismissing an old
message never rejects a newer draft. An hourly check catches stray buttons.

If Discord can't update the public panel, the approval stays saved.
The receipt shows the update is pending until the panel is live. Reposts
also retry cleanup of the old message without posting another copy.

The editor and admin message group new things from chat, returning
things, rotations, weekly modifiers and things staying on the shelves.
Each offer shows its cost, stock and reason. Price and stock changes
compare the proposed order with the previous regular order, not the
number of units left. A temporary variant doesn't count as a rotation.

For each new proposal Lilly reads every general thing and up to 500
messages per selected ideas channel from the past seven days. If that's
more than her model can hold, she reads the newest messages from each
channel and a random selection of things. The review shows how many
messages she read per channel and flags channels she couldn't read.

Under **Settings > Restock rules**, admins can set the proposal timeout
from 1 to 7 minutes per attempt. The default is 5 minutes. Changing only
the timeout applies to future proposals and keeps the current draft.

**Lilly's shelf limit** defaults to **Auto**, so Lilly chooses how many
shelves to stock. Choose 1 to 6 to set a maximum, not a target. Pins
count toward the limit. Admins can stock more shelves manually.

Lilly submits all six positions together, including empty shelves.
If the order still fails validation after corrections, she gets one more
attempt with a fresh time limit and the same stock report and chat sample.
The editor and review post say when Lilly times out. A failed replacement
keeps the previous draft. A valid submission still counts if Lilly's final
reply times out.

Members who can @mention Lilly can ask her for a thing, even a new one.
"Can I have a horse?" counts as a suggestion for the next shipment.
There's no need to mention the machine or enable chat history.
Lilly can give it a rare appearance, choose the quantity or pass.
A suggestion never reserves anything or changes a pending order.
The machine holds up to 50 distinct requests. Repeats don't add weight.
Approving a draft from Lilly clears the requests she saw, not later ones.

Lilly can bring back any eligible general thing that members hold, even
if nobody mentioned it this week. Buying the same thing adds to your
existing `/score` and `/leaderboard` count. There can be one new regular
per order. Apart from exact member requests, inventions need two distinct
messages from the ideas channels.

For restocks, `price_history` shows Lilly each offer's price and how many
units sold out of the quantity stocked. `sales_by_price` compares sales,
sellouts and coins spent at each price. Both cover the last eight scheduled
weeks, for one thing or the whole machine. Modifier weeks are separate.
Skipped shelves and incomplete weeks don't count. Older sales without a
recorded price stay unpriced.

Sales inform the order without forcing a refill or a replacement. Lilly
can rotate one occupied, unpinned shelf, even after a sellout. Stocked
shelves get 2 to 6 units at 1 to 3 coins. Without bonuses, prices cannot
exceed the regular cap. At least two stocked choices must be affordable
on one weekly allowance, or the only choice if just one shelf is stocked.
Admins can repair prices one shelf at a time before approving the full
order. Replacing a pinned thing removes its pin.

`/managethings wipe` also removes a thing from stock, pending requests
and automatic starter choices, even if nobody owns it. This doesn't
prevent a new request or a deliberate addition later.

An unpinned regular can skip one delivery. To do this in the preview,
keep its name and price and enter `0` for stock. The shelf stays blank
and unavailable to buy. The next order starts from its usual quantity.
Missing a delivery doesn't count as a week of poor sales.

In `/vending manage`, moderators can open **Modifiers** to save a public
name and a prompt like "Some things are sticky this week." The starter
prompts are editable too. Sticky asks Lilly to prefix the original name
with `sticky `, Factory Seconds offers slightly damaged things for one
coin, and Supply chain issues can mean a substitute or an empty shelf.
These are prompts, not formulas. The other sections require Administrator.

Administrators can turn automatic modifiers on or off in **Settings >
Restock rules** and set the number of normal weeks between them.
In `/vending manage` or the editor, leave the choice to Lilly, skip a
restock's modifier or queue a specific prompt, even with automatic
selection off. A queued choice survives retries. It applies once, when
the restock is approved.
The next delivery starts from the normal shelves. Edits to a regular
shelf in Lilly's proposal carry over even when another shelf has a
weekly variant. Bought variants like `sticky horse` stay in `/score`
and can be given away with `/give`.

To deliver an early preview, select **Force restock** > **Restock now**.
This applies that exact preview immediately, including edits and any
modifier. It doesn't change balances, pay an allowance or move the next
scheduled restock. Lilly still prepares a fresh proposal at the scheduled
time.

If Lilly is unavailable, retry or build the restock manually. Maintenance
is independent: ending it never bypasses approval, and neither a scheduled
nor a forced restock reopens a machine still under maintenance.

`/give user:@friend thing:hotdog` posts an offer after private confirmation.
Only the recipient can accept or pass. Only the sender can withdraw.
Deleting an open offer cancels it without transferring anything.
Coins and event collections can't be gifted.

## Quick Start

### Prerequisites
| Item | Why |
|------|-----|
| Go 1.23+ | Build & run the bot |
| Discord bot token | Auth to Discord API |
| IGDB client id/secret | Game lookup & metadata features |

### Adding a Module (Summary)
Create `internal/commands/modules/<name>/`, implement `New` + `Register`, optional `Service()`, then add to `registerModules()`.

## Architecture

Reference docs: `docs/ARCHITECTURE.md` (concepts), `docs/ARCHITECTURE_DIAGRAM.md` (visuals).

### Core Pieces
| File/Dir | Role |
|----------|------|
| `internal/commands/module_handler.go` | Registers modules & routes interactions |
| `internal/commands/types/` | Interfaces: `CommandModule`, `ModuleService`, `Dependencies` |
| `internal/commands/modules/` | One folder per feature (slash commands + helpers) |

### Module Pattern
Each module provides:
1. `New(deps *types.Dependencies)` – construct module with shared resources.
2. `Register(cmds map[string]*types.Command, deps *types.Dependencies)` – define slash command(s).
3. (Optional) `Service() types.ModuleService` – background lifecycle hooks.

### Services
| Module | Service Functionality |
|--------|-----------------------|
| `say` | Scheduled message dispatch |
| `welcome` | New member welcome workflow |

### Interaction Routing
UI interactions (modals/components) for complex modules (e.g. LFG) are forwarded directly to the module for cohesion. This keeps embedding/modal logic local to the feature.

## Deployment

Add `deploy-dev` label to a PR → CI deploys branch to dev bot automatically (no manual config).
Production releases run automatically for source changes on `main`, after the
`production` environment's approval gate.

By default, production builds and deploys the public container. Set the
`production` environment variable `ACA_RELEASE_JOB` to use an existing Azure
Container Apps job in `ACA_RESOURCE_GROUP` instead. This path does not build or
deploy the public image first. The same Azure OIDC identity needs permission to
read the job template, start executions, and read execution status.

The job must have a container named `release` that accepts the exact workflow
commit as `PUBLIC_SHA` and performs the complete release, including readiness
checks. The helper copies the full execution template and overrides only that
variable for the execution. It starts once and waits up to 40 minutes for that
exact execution to succeed; the workflow allows 60 minutes. Configure a bounded
job timeout, such as 30 minutes. Failures do not fall back to the public image.
Only generic status is printed. Inspect Azure execution history and logs for
details, especially before retrying an unconfirmed start. No job templates or
execution logs are uploaded as workflow artifacts.

If config changes required, coordinate via Discord before merging.

## Contributing

Generally, you can follow this approach:

1. Fork the repository
2. Create a feature branch
3. Make your changes
4. Submit a pull request

However, given the complexity of deploying the changes requiring a bot token, IGDB token, config file, etc. it's dramatically easier for you to contribute if you test your changes using the development bot instance by adding the `deploy-dev` labels to PRs. Adding this label will automatically deploy your branch to the developement bot instance without you needing to configure anything. If you don't have access to label PRs, please reach out in the GamerPals discord server at https://discord.gg/gamerpals. If you need to make manual config changes on either the production bot or developement bot, that's another reason to reach out in the Discord.

## License

Copyright (c) 2025 Kynan Ware all rights reserved.

Lilly's Pad uses [GNU Unifont](https://unifoundry.com/unifont/) under the
[SIL Open Font License](internal/commands/modules/vending/assets/Unifont-OFL.txt)
and the [SteelSeries Unifont reader](internal/commands/modules/vending/assets/Unifont-reader-LICENSE.txt)
under the BSD 3-Clause license.

## Support

For support, make a ticket in [GamerPals Discord server](https://discord.gg/gamerpals) or open an issue on GitHub.

## Privacy

See the [BestPal Privacy Policy](PRIVACY.md). Data deletion requests should be
made through a private support ticket in the
[GamerPals Discord server](https://discord.gg/gamerpals).
