package config

#ChannelName: string & !~"^#" & !=""

// The envelope attribute for a custom profile field. The participant's own
// attributes are taken.
#ProfileAttribute: =~"^[a-z][a-z0-9_]*$" & !="id" & !="name" & !="full_name" & !="email" & !="title" & !="tz"

// Go duration string, for example "500ms", "4s" or "1h30m".
#Duration: string & =~"^([0-9]+(\\.[0-9]+)?(ns|us|ms|s|m|h))+$"

#Config: {
	// Where the bot answers. By default nowhere, and the responder refuses to
	// start until all is set or allow lists a channel.
	channels: {
		// Every channel the bot is in, except direct messages and channels
		// shared with other organisations (Slack Connect).
		all: bool | *false
		// Channels answered whatever their kind, by name.
		allow: [...#ChannelName]
		// Channels never answered, even when in allow.
		deny: [...#ChannelName]
	}

	slack: {
		api_url:      string | *"https://slack.com/api/"
		http_timeout: #Duration | *"30s"
		debug:        bool | *false
		// Files holding the Slack app-level (xapp-…) and bot (xoxb-…) tokens
		// ("~/" expands to the home directory). SLACK_APP_TOKEN and
		// SLACK_BOT_TOKEN win when set.
		app_token_file?: string
		bot_token_file?: string
		// The status set under a thread while the agent works on it; empty
		// sets none. Slack may show its own label instead of the text.
		working_status: string | *"is writing..."
		// Custom profile fields added to each participant, as attribute: label.
		profile_fields?: [#ProfileAttribute]: string & !=""
	}

	t3: {
		mcp_url:         string | *"http://127.0.0.1:3773/mcp"
		project_id:      string & !=""
		environment_id?: string
		model?: {
			model:        string
			provider?:    string
			instance_id?: string
			// Model options by ID, for example thinking: "medium".
			options?: [string]: string | bool | number
		}
		runtime_mode: *"approval-required" | "auto-accept-edits" | "auto" | "full-access"
		// File holding the MCP bearer token ("~/" expands to the home directory).
		// The T3_MCP_TOKEN variable wins when set. The responder warns before the
		// expiry that t3-auth finish records in <token_file>.expires.
		token_file?:  string
		reply_tool:   string | *"reply_in_slack_thread"
		reply_output: string | *"Message emitted for forwarding."
	}

	store: path: string | *"slack_responder.db"

	// Turns across all threads. A conversation whose message would start a
	// turn while every slot is taken waits in line for one.
	queue: {
		// Agent turns that run at once.
		slots: int & >0 | *1
		// Conversations that may wait in line. A mention beyond that is turned
		// away; 0 turns every one away while the slots are taken.
		size: int & >=0 | *5
	}

	poll: {
		fast:       #Duration | *"1s"
		quiet:      #Duration | *"4s"
		waiting:    #Duration | *"15s"
		background: #Duration | *"30s"
		// How long a thread stays on fast polling after a message is sent.
		fast_for: #Duration | *"3m"
		// Mapped threads active within this window keep a background poll.
		recent: #Duration | *"168h"
	}

	// Files shared in Slack, in forwarded messages and their earlier messages.
	files: {
		// The folder shared files are saved in, a folder per conversation. The
		// agent's sandbox mounts it read-only at the same path. Without it,
		// files are described and text files previewed only.
		// Letters, digits, '.', '_', '-', '+' and '/' only, so the agent's
		// Markdown links to the files need no escaping.
		dir?: string & =~"^/[A-Za-z0-9._+/-]+$"
		// Bytes of text-file preview per forwarded message, shared by its
		// text files. 0 leaves the preview out.
		text_bytes: int & >=0 | *8000
		// How long a conversation's files are kept after its last activity.
		keep: #Duration | *"720h"
	}

	delivery: {
		interval:     #Duration | *"5s"
		max_attempts: int & >0 | *8
	}

	inbox: {
		retry:        #Duration | *"5s"
		max_attempts: int & >0 | *20
	}
}

#Config
