# BestPal Privacy Policy

Last updated: December 24, 2026

BestPal is a community bot operated for the r/GamerPals Discord server. This
policy explains what Discord data BestPal processes, why it is used, how long
it is retained, and how members can request deletion.

## Data BestPal processes

BestPal may process:

- Discord user, server, channel, role, message, and thread identifiers.
- Member information such as roles, display names, and server join times.
- Data members provide to BestPal features, including game selections, Squad
  preferences, event inventories, scores, and interaction responses.
- Message text, embeds, attachments, and reactions needed for anti-scam
  moderation, private moderator audit logs, message search, support-ticket and
  Squad transcripts, and explicitly requested introduction lookups.

BestPal does not use Discord data for advertising, data brokerage, user
profiling, or eligibility decisions.

## How data is used

Discord data is used only to operate GamerPals community features, including:

- New-member onboarding and temporary role management.
- Moderation, anti-scam detection, and private audit records.
- Looking-For-Group and Squad matching.
- Community events, inventories, scores, and leaderboards.
- Moderator-requested search exports and channel transcripts.
- A role-gated assistant that responds when an authorized member explicitly
  mentions it.
- Weekly and administrator-requested proposals for Lilly's Pad. These use
  general thing names, prices, aggregate sales, stock and eligible moderator-written
  modifier prompts. For each thing, Lilly sees the total copies held, the
  number of holders and how many hold more than one. The report does not
  include individual holdings, buyer identities or wallet balances.
  Chat suggestions are off by default. After notifying members, an
  administrator can select up to five public text channels for ideas.
  Each new proposal from Lilly samples up to 500 messages per selected
  channel from the last seven days. DMs, threads, the review channel,
  attachments and bot messages are not used. The private review shows how
  many messages were shared with Lilly per channel. Separately, when a
  member @mentions Lilly to ask for a thing or request stock, Lilly treats
  it as a vending suggestion even when chat history is off. Members'
  messages are not used to set individual prices or decide who can buy.

## Storage and retention

- Operational feature data is stored in a SQLite database hosted on encrypted
  Azure storage for as long as it is needed to provide the applicable feature.
- BestPal does not keep a separate off-platform database of message content.
- When a Squad is deleted, its transcript may be written to an encrypted,
  permission-restricted file while BestPal delivers it to a private moderator
  channel in Discord. The file is deleted after successful delivery and has a
  hard maximum retention period of 24 hours.
- Support-ticket transcripts and moderator message-search exports are generated
  in memory and delivered directly to Discord.
- Message audit entries are posted into private moderator channels in Discord
  and are not mirrored into an off-platform message database.
- Images checked by ScamGuard are processed in memory and discarded. BestPal
  stores only perceptual hashes of moderator-designated scam images.
- Application log files, when enabled, are deleted after three days.
- Gift offers expire after ten minutes or are removed when the bot sees
  the open offer's message deleted. Completed or expired offers are
  removed after the Discord message is updated. Vending stores wallet
  balances, approved stock, up to eight scheduled weeks of per-thing
  prices, stock and sales totals, and the pending proposal. It keeps reasons,
  per-channel message counts and whether an addition came from chat, not
  the sampled chats. Direct requests store the item name, not the requester
  or the original message, until a proposal that considered it is approved
  or the thing is wiped or renamed.
  Obsolete vending controls are removed using the bot's own messages in
  the configured panel and review channels. Failed cleanups keep channel
  and message IDs for retry. Modifier prompts stay until edited or deleted.
  A queued copy stays until replaced or approved.
  Purchase and wallet adjustment history is pruned at weekly rollover
  after 90 days. Bonus reasons are also posted to the admin channel.

## Service providers

BestPal uses:

- Microsoft Azure to host the application and its encrypted storage.
- GitHub Copilot for on-demand assistant requests and Lilly's Pad restock
  proposals. If chat suggestions are enabled, the bot filters mentions,
  links and identifiers and masks sampled author names before sending
  message text for inference. Custom emoji names can be included without
  their Discord IDs. The bot does not save the source chats in
  its database. It requests deletion of the temporary proposal session
  when finished. An administrator reviews the proposed items before sale.
- GitHub Models for inference when BestPal automatically summarizes a closed
  support ticket, or when a member invokes translation, introduction rollup,
  or emoji-response features. The applicable message content is sent with each
  request.
- Twitch IGDB for game search and metadata. BestPal sends game search text, not
  message history or member lists, to IGDB.

Message content is not used to train or fine-tune AI or machine-learning
models.

## Data sharing

BestPal does not sell Discord data or share it with advertisers or data
brokers. Data is shared only with the service providers listed above as needed
to operate BestPal, or when required by law.

## Data deletion requests

Members may request deletion by opening a private support ticket in the
[GamerPals Discord server](https://discord.gg/gamerpals) and asking for the
BestPal bot owner or a moderator. Do not post a Discord user ID in a public
GitHub issue.

Deletion is performed manually. We will locate and delete off-platform BestPal
records associated with the requesting member's Discord user ID, except where
retention is required for security, abuse prevention, or legal compliance.

## Security

BestPal data is encrypted at rest using Azure Storage encryption. Access to the
production environment, secrets, database, and transcript files is restricted
to the bot operator.

## Changes and contact

This policy may be updated when BestPal's functionality or data practices
change. Questions or privacy requests should be submitted through a private
support ticket in the
[GamerPals Discord server](https://discord.gg/gamerpals).
