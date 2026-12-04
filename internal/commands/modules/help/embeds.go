package help

import (
	"gamerpal/internal/utils"

	"github.com/bwmarrin/discordgo"
)

// helpCommandsEmbed creates the main help embed showing all available commands
func helpCommandsEmbed() *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{
		Title:       "🎮 Best Pal Bot - Help",
		Description: "A bot for r/GamerPals. Check out the code on [GitHub](https://github.com/BagToad/BestPal)",
		Color:       utils.Colors.Info(),
		Fields: []*discordgo.MessageEmbedField{
			{
				Name:   "🤖 Available Commands:",
				Inline: false,
			},
			{
				Name:   "/ping",
				Value:  "Check if the bot is responsive",
				Inline: false,
			},
			{
				Name:   "/intro",
				Value:  "Look up a user's latest introduction post\n• Use `/intro` to find your own introduction\n• Use `/intro user:@username` to find someone else's introduction",
				Inline: false,
			},
			{
				Name:   "/lfg now",
				Value:  "Mark yourself as looking for group in an LFG thread\n• Use `/lfg now region:Region message:Text player_count:X` to post",
				Inline: false,
			},
			{
				Name:   "/score",
				Value:  "See what someone has\n• Use `/score` for yourself or `/score user:@username` for someone else",
				Inline: false,
			},
			{
				Name:   "/leaderboard",
				Value:  "See who has the most of something\n• Use `/leaderboard thing:horses`",
				Inline: false,
			},
			{
				Name:   "/bucket",
				Value:  "Check your trick-or-treat bucket\n• Use `/bucket` for yourself or `/bucket user:@username` for someone else",
				Inline: false,
			},
			{
				Name:   "/candy-leaderboard",
				Value:  "See who has the most candy and souvenirs",
				Inline: false,
			},
			{
				Name:   "/squad",
				Value:  "Get matched into a small squad with people who play the same games\n• `/squad join` - pick your games and join the queue\n• `/squad leave` - leave the queue or your squad\n• `/squad rename` - rename your squad's thread",
				Inline: false,
			},
			{
				Name:   "/trivia",
				Value:  "Start an interactive trivia round (individual or team game)\n• Locked-in hidden votes until the timer expires or the host/mod clicks End Round\n• Supports custom emojis/pics per option, multi-select, and per-host team games\n• Use `/trivia-end` to finish your active team game and clear teams",
				Inline: false,
			},
			{
				Name:   "/help",
				Value:  "Show this help message",
				Inline: false,
			},
			{
				Name:   "🛠️ Moderator Commands:",
				Inline: false,
			},
			{
				Name:   "/userstats",
				Value:  "Show member statistics for the server\n• Use `stats:overview` or `stats:daily` for different views",
				Inline: false,
			},
			{
				Name:   "/search",
				Value:  "Search server messages and export the results as a CSV spreadsheet\n• Use `/search content:text author:@user` (all filters optional)\n• Use `page_start:2 page_end:5` to export only a range of pages (25 results per page)",
				Inline: false,
			},
			{
				Name:   "/say",
				Value:  "Send an anonymous message to a specified channel\n• Use `/say channel:#general message:Hello everyone!` to send a message",
				Inline: false,
			},
			{
				Name:   "/schedulesay",
				Value:  "Schedule an anonymous message to be sent later\n• Use `/schedulesay channel:#general message:Text timestamp:123456789` to schedule",
				Inline: false,
			},
			{
				Name:   "/listscheduledsays",
				Value:  "List the next 20 scheduled messages",
				Inline: false,
			},
			{
				Name:   "/cancelscheduledsay",
				Value:  "Cancel a scheduled message by ID\n• Use `/cancelscheduledsay id:123` to cancel",
				Inline: false,
			},
			{
				Name:   "/lfg-admin",
				Value:  "LFG admin commands\n• `/lfg-admin setup-find-a-thread` - Set up find-a-thread panel\n• `/lfg-admin setup-looking-now` - Set up Looking NOW feed channel\n• `/lfg-admin refresh-thread-cache` - Rebuild thread cache",
				Inline: false,
			},
			{
				Name:   "/squad-admin",
				Value:  "Squad moderation\n• `status` / `user` / `dryrun` - see the queue, next pairing and what a pairing would do\n• `run-now` - pair now\n• `create` - make a squad from members you pick\n• `add` / `remove` / `delete` / `queue-remove` - manage squads and the queue\n• `refresh-permissions` - apply visibility changes to existing squads\n• `intro-backfill` - add the Join a squad button to intros from the last N days",
				Inline: false,
			},
			{
				Name:   "/gamesubs",
				Value:  "Xbox Game Pass & PlayStation Plus updates\n• `/gamesubs run` - preview or post a digest filtered by service, list, subscription tier, date range, platforms, multiplayer, genre, cloud, or market\n• `/gamesubs status` - view schedule, next run, and tracked baselines\n• `/gamesubs seed` - seed or clear tracked baselines",
				Inline: false,
			},
			{
				Name:   "🚀 Admin Commands:",
				Inline: false,
			},
			{
				Name:   "/prune-inactive",
				Value:  "Remove users without any roles (dry run by default)\n• Use `execute:true` to actually remove users",
				Inline: false,
			},
			{
				Name:   "/prune-forum",
				Value:  "Find forum threads whose starter post was deleted\n• Use `forum:#channel execute:true` to delete threads",
				Inline: false,
			},
		},
	}
}
