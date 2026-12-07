#!/usr/bin/env bash
# Installs and manages the responder's systemd user service
# (slack-responder.service) for `task service:install`, `task run:prod`, and
# `task stop:prod`. Tokens come from config.yml (slack.app_token_file,
# slack.bot_token_file, t3.token_file); logs go to the systemd journal.
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo"

unit_name=slack-responder.service
unit_template="$repo/systemd/slack-responder.service.in"
unit_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
unit_path="$unit_dir/$unit_name"

require_user_systemd() {
	if ! command -v systemctl >/dev/null || ! systemctl --user show-environment >/dev/null 2>&1; then
		echo "No systemd user manager is available" >&2
		return 1
	fi
}

check_linger() {
	local user
	user=$(id -un)
	if [[ $(loginctl show-user "$user" -p Linger --value 2>/dev/null || true) != yes ]]; then
		echo "Lingering is off, so the responder will not start on boot or survive logout; turn it on with: loginctl enable-linger $user" >&2
	fi
}

install_unit() {
	require_user_systemd
	mkdir -p "$unit_dir"

	local escaped_repo tmp
	escaped_repo=$(printf '%s\n' "$repo" | sed 's/[&|\\]/\\&/g')
	tmp=$(mktemp "$unit_dir/.$unit_name.XXXXXX")
	trap 'rm -f "$tmp"' RETURN
	sed "s|@WORKDIR@|$escaped_repo|g" "$unit_template" >"$tmp"

	local changed=0
	if ! cmp -s "$tmp" "$unit_path" 2>/dev/null; then
		mv "$tmp" "$unit_path"
		changed=1
	else
		rm -f "$tmp"
	fi
	trap - RETURN

	systemctl --user daemon-reload
	systemctl --user enable "$unit_name" >/dev/null
	check_linger

	if ((changed)); then
		echo "Installed and enabled $unit_path"
	else
		echo "Unit $unit_path is up to date and enabled"
	fi
}

start_service() {
	install_unit

	# Stop a legacy transient scope if one is still running.
	if systemctl --user is-active --quiet slack-responder.scope 2>/dev/null; then
		systemctl --user stop slack-responder.scope
	fi

	local since
	since=$(date '+%Y-%m-%d %H:%M:%S')
	systemctl --user restart "$unit_name"

	for _ in $(seq 30); do
		if ! systemctl --user is-active --quiet "$unit_name"; then
			echo "$unit_name failed during startup; recent logs:" >&2
			journalctl --user -u "$unit_name" --since "$since" --no-pager -n 30 >&2
			return 1
		fi
		if journalctl --user -u "$unit_name" --since "$since" --no-pager 2>/dev/null | grep -q "Connected to Slack with Socket Mode"; then
			local pid
			pid=$(systemctl --user show -p MainPID --value "$unit_name")
			echo "Started $unit_name (PID $pid); follow logs with: journalctl --user -u $unit_name -f"
			return
		fi
		sleep 0.5
	done

	local pid
	pid=$(systemctl --user show -p MainPID --value "$unit_name")
	echo "Started $unit_name (PID $pid), not connected to Slack after 15s yet; check logs with: journalctl --user -u $unit_name -n 50"
}

stop_service() {
	require_user_systemd
	if systemctl --user is-active --quiet "$unit_name" 2>/dev/null; then
		systemctl --user stop "$unit_name"
		echo "Stopped $unit_name"
	else
		echo "$unit_name is not running"
	fi
}

case "${1:-}" in
install) install_unit ;;
start) start_service ;;
stop) stop_service ;;
*)
	echo "usage: $0 install|start|stop" >&2
	exit 2
	;;
esac
