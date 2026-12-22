# hv, tmux, Zellij, and Windows Terminal

Choose by what you need to keep track of: [coding-agent state](HV.md#reading-the-screen),
[general-purpose terminal sessions][tmux-guide], [repeatable terminal workspaces][zellij-layouts],
or [tabs and profiles in one Windows app][wt-overview]. You can use a multiplexer
inside a terminal emulator; these are not mutually exclusive choices.

| Question | hv | tmux | Zellij | Windows Terminal tabs |
| --- | --- | --- | --- | --- |
| Native Windows, without WSL? | Yes, with [ConPTY panes and a named-pipe daemon](HV.md#what-works-today-and-what-does-not). | [Upstream lists Unix-like systems, not native Windows][tmux-platforms]. | Yes; [native Windows installer and binaries][zellij-install]. | Yes; [native Windows app][wt-install], with WSL profiles also available. |
| Do jobs survive closing the window? | Yes, [while the daemon stays alive](HV.md#panes-the-daemon-and-detaching). After a crash or reboot, restore relaunches agents; it [does not recover in-flight work](HV.md#what-works-today-and-what-does-not). | Yes, [while the tmux server and session are running][tmux-guide]; reattach without restarting the jobs. | Yes, when the client [detaches on close][zellij-close]. [Resurrection][zellij-resurrection] after an exit reconstructs the layout and can rerun commands; it is not live-process recovery. | [Saved window layout][wt-startup] restores panes and profiles, not their contents or a live job. |
| Which agent is waiting? | [Ranked Inbox, waiting agents first](HV.md#reading-the-screen). [Real-turn verification of waiting/working/idle is documented for Claude Code](AGENTS-SUPPORTED.md#support-matrix), not for every CLI. | Inspect pane output; [built-in activity and bell alerts][tmux-guide] report terminal events, not why an agent is waiting. | [Attention Inbox across sessions][zellij-inbox]; [program reports, bells, and other signals][zellij-integrations] determine what appears. | [Profile bell settings][wt-bell] can call attention to a tab/window; a bell is not an agent-state report. |
| How can another agent script it? | [JSON CLI and stdio MCP server](AGENT-API.md) for daemon-owned agents. | [CLI and control mode][tmux-control] for terminal sessions, not an agent-state API. | [CLI actions][zellij-cli] for sessions and panes, including attention actions, plus a [plugin API][zellij-plugins]. | [`wt` commands][wt-cli] open tabs and panes and choose profiles; that's layout automation, not supervision of agent state. |
| Splits and layouts? | [Side-by-side or stacked splits and a live agent grid](HV.md#the-grid-every-agent-at-once); [drag dividers to resize](HV.md#keys--a-pane). | [Interactive splits and preset window layouts][tmux-layouts]. | [Declarative KDL layouts][zellij-layouts] for panes and tabs, including layout switches at runtime. | [Split, resize, and move panes][wt-panes]; [profiles and `wt` commands][wt-cli] can reproduce a starting arrangement. |
| What about remote work? | [SSH to the host, then `hv attach`](ROADMAP.md#non-goals); the daemon's control channel is local to its host and user account. | [Run tmux on the SSH host and reattach after disconnecting][tmux-guide]. | [Remote sessions over SSH][zellij-remote] or [the optional web client][zellij-web]. | [SSH from a Terminal profile][wt-ssh]; to reattach later, run a session manager on the remote host, for example [tmux][tmux-guide]. |
| How established is it? | [Pre-1.0](../README.md#status); review the [known limits](HV.md#what-works-today-and-what-does-not). | [Long release history][tmux-releases] and a [community plugin manager][tmux-plugins]. | [A published release history][zellij-news], with [WASM plugins][zellij-plugins] and [native Windows packages][zellij-install]. | [Stable and Preview release channels][wt-releases] for a general-purpose terminal. |

## When not to use hv

- **Choose tmux** if most of your work is on a remote Unix-like machine and
  you already use [SSH reattach][tmux-guide], [scripts][tmux-control], or
  [tmux plugins][tmux-plugins]. Its [long release history][tmux-releases]
  matters more than agent-specific ranking if you mostly run shells, editors,
  and builds.
- **Choose Zellij** if you need to share [repeatable layouts][zellij-layouts],
  extend the workspace with [plugins][zellij-plugins], or want
  [remote sessions in a browser][zellij-web]. Its [Inbox][zellij-inbox] is
  also worth trying if the programs you run already emit the
  [signals Zellij reads][zellij-integrations].
- **Stay with Windows Terminal tabs** if you mainly want [local profiles
  and splits][wt-overview] and [saved window layouts][wt-startup] are enough.
  For live sessions that you can reconnect to, put a multiplexer inside your
  terminal instead, such as [hv](HV.md#panes-the-daemon-and-detaching) or
  [tmux][tmux-guide].
- **Don't choose hv for a network control API or for crash-proof live
  processes.** [Remote attach is over SSH](ROADMAP.md#non-goals), and
  [restoring the roster relaunches processes](HV.md#what-works-today-and-what-does-not).
  If you want the ranked Inbox or the CLI/MCP agent controls, check the
  [agent support matrix](AGENTS-SUPPORTED.md#support-matrix) before relying on a
  particular integration.

[tmux-platforms]: https://raw.githubusercontent.com/tmux/tmux/master/README
[tmux-guide]: https://github.com/tmux/tmux/wiki/Getting-Started
[tmux-layouts]: https://github.com/tmux/tmux/wiki/Getting-Started#splitting-the-window
[tmux-control]: https://github.com/tmux/tmux/wiki/Control-Mode
[tmux-releases]: https://github.com/tmux/tmux/releases
[tmux-plugins]: https://github.com/tmux-plugins/tpm
[zellij-install]: https://zellij.dev/documentation/installation.html
[zellij-close]: https://zellij.dev/documentation/options.html#on_force_close
[zellij-resurrection]: https://zellij.dev/documentation/session-resurrection.html
[zellij-inbox]: https://zellij.dev/documentation/inbox.html
[zellij-integrations]: https://zellij.dev/documentation/inbox-integrations.html
[zellij-cli]: https://zellij.dev/documentation/cli-actions.html
[zellij-layouts]: https://zellij.dev/documentation/layouts.html
[zellij-plugins]: https://zellij.dev/documentation/plugins.html
[zellij-remote]: https://zellij.dev/faq/
[zellij-web]: https://zellij.dev/documentation/web-client.html
[zellij-news]: https://zellij.dev/news/
[wt-install]: https://learn.microsoft.com/en-us/windows/terminal/install
[wt-overview]: https://learn.microsoft.com/en-us/windows/terminal/
[wt-startup]: https://learn.microsoft.com/en-us/windows/terminal/customize-settings/startup
[wt-bell]: https://learn.microsoft.com/en-us/windows/terminal/customize-settings/profile-advanced#bell-notification-style
[wt-cli]: https://learn.microsoft.com/en-us/windows/terminal/command-line-arguments
[wt-panes]: https://learn.microsoft.com/en-us/windows/terminal/panes
[wt-ssh]: https://learn.microsoft.com/en-us/windows/terminal/tutorials/ssh
[wt-releases]: https://github.com/microsoft/terminal/releases
