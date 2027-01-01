# devtools

`devtools` is a small Go CLI for managing development checkouts as Git worktrees, and the terminal multiplexer that pairs each worktree with a session.

devtools is its own multiplexer: a server per machine keeps the sessions, their tabs and panes, and every terminal window is a client of it (`devtools attach`). The client draws a status row, has a key table and copy mode, and opens the hub, the switcher over every worktree, bookmark, session and agent, on this machine and on the other machines named in the [config](#configuration). A session on another machine is shown in the same window over `ssh <machine> devtools bridge`; nothing listens on the network.

Two other multiplexers can be used instead, through the same commands:

- tmux, the fallback for when the devtools server is down: `DEVTOOLS_MULTIPLEXER=tmux devtools attach`.
- herdr, for a machine that still has it installed.

Each backend does what its multiplexer does natively and nothing more. A command or a part of the hub that needs a capability the backend lacks says so and exits with status 1, or is not shown; nothing is emulated:

| Capability | devtools | tmux | herdr |
| --- | --- | --- | --- |
| `machines`: sessions of other machines, shown in this window | yes | no | no |
| `agent-status`: the coding agents and their state, `devtools agents` | yes | no | yes |
| `window`: the status row, the key table, copy mode, `devtools keys` | yes | no | no |
| `pane-focus`: `devtools pane focus` | yes | no | no |
| `layout`: `devtools session list --json`, `devtools pane list --json` | yes | no | no |
| `detached-open`: open a session that no window shows | yes | yes | no |

Which backend a command uses: inside a devtools, tmux or herdr pane, that multiplexer; a `DEVTOOLS_MULTIPLEXER` that names another one is refused. Elsewhere `DEVTOOLS_MULTIPLEXER` (`devtools`, `tmux` or `herdr`), then the `multiplexer` line of the config, then devtools. A backend that is not available is an error that says so; devtools never falls back to another one on its own. A devtools window is not started inside a devtools pane or inside tmux, told by `DEVTOOLS_PANE` or `TMUX` or by the terminal answering XTVERSION with that name (which also reaches through ssh); a relay that answers with a name of its own, such as neovim's terminal inside tmux, hides what is around it. Inside screen, zellij or any other terminal it starts as in a plain one.

By default it uses `~/dev` as the workspace root. Multiple roots can be configured; projects are discovered across all of them. Roots come from, in order of precedence:

1. `--root PATH`, repeatable: `devtools --root ~/dev --root ~/work list`
2. `DEVTOOLS_ROOT`, accepting a colon-separated list of paths
3. `root` lines in the config file (see [Configuration](#configuration))
4. `~/dev`

The first root is the primary root: `new` and `clone` create projects there. All other commands search every root.

## Requirements

- Go 1.26 or newer, with cgo: the terminal engine is libghostty-vt, which the Nix dev shell provides
- Git
- ssh, for other machines
- for a phone: sshd with an ed25519 host key on this machine, and curl with HTTP/2 for notifications (macOS has both; the Nix package brings its own curl on Linux)
- tmux or herdr, only to use them as the backend
- Nix, optional, for the provided dev shell and package build

## Install

Build with Nix:

```sh
nix build
```

The flake also has a home-manager module, `programs.devtools`, which writes the config and runs `devtools server` as a user service (`devtools-server` under systemd, launchd on macOS).

## Usage

```sh
devtools [--root PATH]... <command> [args]
```

Commands:

```sh
devtools attach
devtools new <project-name>
devtools clone <repo-url> [project-name]
devtools migrate [--allow-dirty] [path]
devtools work [branch] [--from <start-point>]
devtools merge [--squash]
devtools update [--all]
devtools push
devtools rebase [--onto <base>]
devtools done [worktree] [--force] [--keep-branch] [--allow-main]
devtools list
devtools status [--all]
devtools switch [path-or-query]
devtools pick
devtools sessions
devtools agents [--json]
devtools keys
devtools session list --json
devtools pane list --json
devtools pane focus --direction left|right|up|down
devtools server [status [--json] | restart [--yes] [--cold]]
devtools pair <name>
devtools pair list
devtools pair remove [--machines | --forget <machine>] <name>
devtools version
devtools bookmark add <name> [path]
devtools bookmark remove <name>
devtools bookmark list
```

Common flow:

```sh
devtools clone git@github.com:owner/repo.git repo
cd ~/dev/repo/main
devtools work feature/example
devtools merge
```

`clone` creates a bare repository at:

```text
<root>/<project>/.bare
```

and creates the default branch as a worktree at:

```text
<root>/<project>/<branch>
```

Feature branches are converted to filesystem-safe worktree names, so `feature/example` becomes `feature-example`.

## The switcher

`devtools pick`, `devtools switch` without a target, `devtools sessions` and `devtools work` without a branch open the switcher, the hub: one list of every worktree, bookmark and open session. In a devtools window it opens over the window, the prefix key (`ctrl+space`) and `o` open it too; in tmux and herdr it runs in the pane or popup the command was typed in; from a plain terminal the window starts with it open.

```text
  › Switch to a worktree, or name a new feature          all  sessions  agents
  ────────────────────────────────────────────────────────────────────────────
  curiensis-website    8 changed
▎ devtools             5 changed
  └ popup-redesign     3 changed   ↑2   ● working     Rework the switcher
  kakeibo              1 changed   ↑2     open
  xcloud               8 changed        ○ idle        Slow VM spawn on prod-node-5801
  ├ feature-refactor                    ◆ needs you   Approve rm?
  └ fix-login                             open

  macmini ────────────────────────────────────────────────────────────────────
  blog                                  ● working     Draft the post

  ⏎ switch   ⌃N new feature   ⌃G merge into main   tab sessions   esc close
```

Each project is one row, named by the project and standing for its main worktree, with its feature worktrees branching off below it the way `git log --graph` draws them. When a filter leaves out the main worktree, the project's name stays above its features in a dim colour, as context rather than a row to pick. The marked row is where you are: the current directory. The columns are uncommitted changes, how far the branch is ahead of and behind its upstream, and the state of its session: `open`, or what its agent is doing (`working`, `idle`, `done`, `needs you`) followed by the agent's terminal title. A clean, pushed worktree without a session shows nothing.

Typing filters the list the way fzf does. When the text names no existing worktree, it can become a feature: the last row offers `New feature <name> in <project>, from <worktree>`, branching from the worktree you are in, and enter on it creates the worktree and switches to it. Spaces become dashes. Prefix the name with a project, `xcloud/fix-login`, to start it in another project from its main worktree.

Keys:

- `enter` switches to the selected row, or creates the feature on the create row
- `↑` `↓` or `ctrl+k` `ctrl+j` move
- `ctrl+n` creates the feature named by the text
- `ctrl+g` merges the selected feature into main, after asking, like `devtools merge`
- `tab` cycles all, open sessions only and, with `agent-status`, the agents
- `esc` clears the text, then closes

`devtools sessions` opens it on the open sessions only, `devtools agents` on the agents, and `devtools work` without a branch opens it to name a feature in the current project.

On the devtools backend the projects and sessions of [your other machines](#other-machines) show below this machine's, each machine under its name, as soon as it answers. Typing a machine's name lists what is on it, `macmini xcl` say. On tmux and herdr the hub lists this machine only.

## Other machines

Other machines exist only as `machine` lines of the [config](#configuration), by ssh host alias:

```text
machine macmini connect
machine macbook
```

The devtools client reaches a machine by running `ssh -T <alias> devtools bridge`, which connects to the devtools server over there; ssh allocates no terminal and nothing listens on the network. A machine with `connect` is connected while the client runs; one without it is connected when the hub opens or a switch goes there, and let go of 10 minutes after it is no longer shown. Picking a session of another machine in the hub shows it in this window, and the status row names the machine. A machine that does not answer stays in the hub under its name, with the reason.

The ssh logins to a machine are shared: the first one becomes an OpenSSH shared connection (`ControlMaster`) whose control socket lives in `ssh/` under the state directory (`$XDG_STATE_HOME/devtools/ssh`, by default `~/.local/state/devtools/ssh`, mode 0700), and every later link to that machine, from any terminal window, runs over it without logging in again. It stays for 15 minutes after its last link ends and survives 10 minutes without network, so a link that drops on a bad connection comes back on its own once the network does. devtools logs in, and so may ask your ssh agent (a Touch ID prompt, say), only when you are there: when the client starts, when the hub opens, when a switch goes to that machine, and when the terminal gains focus. The redials in the background never log in; when no shared connection is left, the hub says that the machine needs a new ssh login, and opening the hub logs in. A login that failed, a dismissed prompt say, is not tried again by itself: opening the hub or switching there tries again. A control directory too long to leave room for a socket path (more than 43 bytes on macOS, 47 on Linux) shares nothing, and then every link after the first needs one of those moments. The control sockets are unix sockets too; nothing listens on the network.

Nothing received from another machine adds, renames or removes a machine, and everything it sends is drawn without its control characters. Only the devtools backend has other machines; tmux and herdr show this machine only.

## A phone

The iOS app (`ios/`) reaches a machine over ssh, as you do: it logs in to the machine's own sshd, over your private network, with a key in the phone's Secure Enclave that Face ID opens. Nothing of devtools listens on the network, and there is no server in between. Each machine is paired once:

```sh
devtools pair iphone
```

shows a QR code for the app to scan, or to paste as text. The code holds the machine's addresses, its host key and a throwaway key; it works once, for five minutes, and only while the command runs. Then the phone and the terminal show three words, and nothing is paired until you say in the terminal that they are the same: whoever photographed the code and was faster has other words. The phone needs a sshd that lets your user log in with a key (on a Mac: System Settings, Sharing, Remote Login).

The key's line in `~/.ssh/authorized_keys` allows one command, `devtools phone`, without a terminal and without forwarding. That command takes the words for the server's protocol, a conversation of `devtools ai`, and a fixed list of calls, and hands none of them to a shell. **It is not a small permission all the same:** the app starts and answers agents and types into panes, so who holds the unlocked phone and your Face ID has what you have on that machine. `--from 100.64.0.0/10` accepts the key from these addresses alone.

**A lost phone.** On any machine whose config names the others:

```sh
devtools pair remove --machines iphone
```

removes it there and, over ssh, on every machine of the config, also where it has another name. The phone is refused from that moment on, also by a machine whose `authorized_keys` cannot be written, and what it has open ends. The command names the machines that did not confirm it; run it there, or again later.

The paired phones, what they asked to be told and a log of their logins (never content) lie in `phone/` under the state directory. A phone that has a removed id is refused for good; pair it again for a new one.

### Keys that Nix declares

Where `~/.ssh/authorized_keys` leads into the Nix store, devtools cannot add a line, and says so. Either let sshd read a second file and make it once; devtools then writes its lines there:

```nix
services.openssh.authorizedKeysFiles = [ "%h/.local/state/devtools/phone/authorized_keys" ];
```

```sh
mkdir -p -m 700 ~/.local/state/devtools/phone && touch ~/.local/state/devtools/phone/authorized_keys
```

(outside NixOS, an `AuthorizedKeysFile` line of sshd_config that names both files). Or carry the keys by hand: the app shows its public keys as text, and `devtools pair iphone --key '<text>'` prints the line to declare and the text for the app.

### Notifications

With a key of Apple's push service, the server has a notification sent when an agent of this machine asks something, when a turn fails, and when a conversation you follow in the app is done. If you used a window of this server in the last two minutes it waits a minute first, and drops it when you answered. After one it keeps the machine awake for 30 minutes. The key is a `.p8` file of the Apple developer account that signed the app; it goes on every machine that notifies, outside the Nix store and readable by you alone:

```text
phone-push ~/.config/devtools/AuthKey.p8 ABCDE12345 TEAM123456
```

Apple learns that this phone was sent something, and when. The text is encrypted to the phone and signed by the machine; the clear part says "An agent needs you" whatever happened. A Live Activity is the exception: Apple can read whether its conversation works, waits or is done, and since when, never its name. Without the line nothing is sent, and the app says so.

## The ssh agent

The programs in the panes run under the server, not under the terminal you type in, so they have no ssh agent of their own. With an `ssh-agent` line in the [config](#configuration), the server hands one out: a socket at that path which passes every connection on to the ssh agent of the window you worked in last. Point the panes' `SSH_AUTH_SOCK` there (the home-manager module does it, `programs.devtools.sshAgent`), and a `git push` in a pane asks the agent of the machine in front of you, wherever the window runs:

```text
ssh-agent ~/.ssh/agent.sock
ssh-agent-fallback ~/.1password/agent.sock
```

A window's agent is its `SSH_AUTH_SOCK`; for a window of another machine, which reaches this one over `ssh <machine> devtools bridge`, it is the agent that ssh forwards (`ForwardAgent`), and a login from this machine to itself forwards none. A window of this machine without an agent, or whose `SSH_AUTH_SOCK` is the socket of the `ssh-agent` line itself (a terminal here that uses it), gets the `ssh-agent-fallback`, this machine's own agent; a window of another machine that forwards no agent is passed over.

The window you worked in last is the one with the latest key, click, paste or focus gained, also when that input went to a session of another machine or to the hub: a window tells its own machine's server about it (once a second at most). A window that connects again, after a lost link or a live upgrade, keeps its place, and a new window counts as worked in when it starts. Each connection to the socket tries the agents in that order and takes the first that answers, then the fallback; when none answers, the connection is closed. Every program that connects gets an agent of the user's own windows, so the socket is mode 0600 and only the user's own processes are let through.

A machine whose agent socket is forwarded to another machine running devtools passes its windows on: from the desktop, a window that shows a session of the mini signs on the mini with the desktop's agent, which is the agent of whichever window you worked in last there. Two machines must not forward their sockets to each other: each would hand the connection to the other.

The server reads both lines when it starts, a live upgrade included; a path that cannot be listened on (something else answers there) is logged and the server runs without the agent.

## Sleep while an agent works

While a coding agent in a pane of this machine is working (`● working` in [the switcher](#the-switcher)), the server keeps the machine from going to sleep on its own, so an idle desktop does not suspend in the middle of a long run of Claude Code or Codex. The screen still locks and the display still turns off: on Linux the server holds a logind block lock on `sleep` only (`systemd-inhibit --what=sleep`, listed by `systemd-inhibit --list` as `devtools`), and no `idle` lock, so an idle daemon such as hypridle or swayidle still locks and blanks, and only its suspend is refused. On macOS it runs `caffeinate -i`, which lets the display sleep. The lock is released as soon as no agent works: idle, blocked on a question, done, or gone. Each machine's server holds its own machine only, so an agent on another machine keeps that machine awake, not the one whose window shows it. A suspend you ask for is refused too while the lock is held (`systemctl suspend` says what inhibits it; `systemctl suspend -i` overrides it), but closing the lid of a laptop still suspends it unless logind's `LidSwitchIgnoreInhibited` is set to `no`.

The lock is held by a helper that ends with the server, also when it crashes, and is taken again by the new build after a live upgrade. A machine without systemd-inhibit (no logind) logs it and runs without. To turn it off, set it in the service's environment and restart the service once (`devtools server restart --cold`):

```nix
programs.devtools.server.environment.DEVTOOLS_INHIBIT_SLEEP = "0";
```

## Images in panes

A program in a pane can show images with kitty graphics, the way `devtools ai` draws the images of a conversation and `kitten icat --unicode-placeholder` shows a file: it transmits the image and draws Unicode placeholder cells (`U+10EEEE`) where the image goes. The pane's server keeps each pane's images and sends them to the windows that show the pane, and a window passes them on to its terminal. A window draws them when its terminal is kitty 0.28 or later or Ghostty 1.0 or later, answers the kitty graphics query, and reports 24-bit colour (a placeholder carries its image's id in its foreground colour, `COLORTERM=truecolor` say); see [`attach`](#attach) for how a window finds that out. Every other window of this devtools shows the placeholder cells as blanks in their background colour, and its terminal is sent no image: a window that does not draw images does not ask for them. A window of a devtools from before this is sent no image either, but it does not blank the cells: it draws them as the characters they are, which its terminal shows as it shows any character it has no glyph for, as a box or a question mark say.

The images go to the terminal under ids of the window's own, so two panes, or two machines, whose programs both use image 1 show two images. A window that attaches, or reconnects after its link to a machine dropped or after a [live upgrade](#server), is sent every image of the panes it shows again, without the program sending anything; a live upgrade carries each pane's images to the new build, as they were once every pane stopped, and which image goes first when room is needed stays the same across all panes (one to a build from before this keeps the programs and loses only their images). An image the program deletes is freed in the terminal too, and so is every image when the window detaches or ends, by `SIGTERM` as well; a pane whose program is started again has its old images deleted before its new ones are sent, even when the new program uses the same ids.

Only what Unicode placeholders need is passed on: images transmitted in the escape itself (`t=d`, PNG, RGB or RGBA, zlib-compressed or not) with virtual placements (`U=1`). Direct placements, which draw at the cursor, images read from a file, a temporary file or shared memory, image numbers (`I=`) and the placement id a placeholder cell names in its underline colour are not: a direct placement is answered as kitty would and drawn nowhere, the file media and image numbers are refused, and a cell names only its image. The bounds: an image is at most 32 MiB of data, and a larger one is refused with kitty's `EFBIG` (unless the program asked for quiet errors, `q=2`) and evicts nothing; an image has at most 64 placements, and a new one past that removes the image's oldest placement, not an image; a placement covers at most 1,000 columns by 500 rows (the largest pane; a larger one is refused with kitty's `EINVAL` rather than drawn smaller, which would show other parts of the image in its cells); and a pane keeps at most 1,024 images and 32 MiB, and all panes of a server together 128 MiB: past one of these the least recently transmitted image goes, quietly, to make room for the new one. Images still arriving take memory only as their data comes, in chunks or in one long escape, at most another 128 MiB over all panes of a server (an escape counts past its first 64 KiB); a transmit in chunks past that is refused with kitty's `ENOMEM`, and an escape that finds no room is dropped whole. A screen clear (`a=d` with `d=a` or `d=A`) leaves the images and their placements alone, as kitty does, so a program can clear the screen and draw an image's placeholder cells again. A window holds at most 128 MiB of images on their way to its terminal, counted as the escapes it writes, and drops any more quietly; it writes nothing to its terminal until it has entered the alternate screen, so an image that arrives as the window starts lands on the screen its cells are drawn on.

## Light and dark

A window follows its terminal between light and dark. While it runs it has the terminal's colour scheme reports on (DEC mode 2031). It turns them off again before it gives the terminal back, however it ends (a detach, a lost server, SIGTERM, SIGINT, SIGHUP or SIGQUIT), and waits for the terminal's answer to a DA1 sent after, so that no report reaches the shell after it. When the terminal reports a change, as Ghostty, kitty and foot do when the desktop switches, also through ssh, the window asks the terminal for its foreground and background again (OSC 10 and 11). A report or an answer that a slow link cuts in two is still taken whole rather than typed into the pane, unless the cut falls straight after its first one or two bytes, where it cannot be told from Escape or alt+[. A terminal without the reports is asked again whenever it gains focus, as before. The window redraws at once in the light or the dark value of each `color` line (see [Configuration](#configuration)), and tells the servers of every machine it is linked to.

The programs in the panes see what a terminal of their own would show them. A pane answers OSC 10 and 11 with the colours of the terminal and `CSI ? 996 n` with its scheme, and a program that turned mode 2031 on (Neovim, Claude Code with its theme `auto`, yazi) is sent `CSI ? 997 ; 1 n` (dark) or `CSI ? 997 ; 2 n` (light) each time it turns the mode on (also when it was on already, as tmux does), at that point among the answers to what it wrote around it, and each time the scheme flips, after the pane's colours changed, so that the OSC 11 it asks straight after answers the new background. While a bracketed paste into the pane is open, a report waits for its end, as do the other answers of the terminal and the input of other windows. New colours of the same scheme send no report, and a program without the mode is sent none.

When several windows show a session, its panes take the colours of the one you worked in last (a key, a click, a paste, a scroll or the focus gained there), the window whose size the session has, much as tmux takes its latest client: working in a window whose terminal has the other scheme flips them, and so does detaching the window worked in last when the one left has the other scheme. A window that just attached, or reconnected after a live upgrade, leaves them as they are until its terminal answered; a session no window shows keeps the colours it had. The mode belongs to the pane's terminal and survives a live upgrade. A window or a server from before this works with one from after it: an older server answers the queries with the new colours but sends no reports, and an older window tells its servers of a change only when it gains focus.

## AI conversations

`devtools ai` talks with Claude Code or Codex in a full-screen view of its own: the messages with their markdown (headings, lists, quotes, tables, code highlighted by language), every command, file change and tool call as a card, and the questions the agent asks as cards you answer with the arrow keys and enter, or a digit for the option of its number, one at a time: a card says how many more wait behind it, and which agent asks when one of its agents does. `[` or `shift+tab` goes back to the question before, keeping the answers given, and `ctrl+x` declines the request without interrupting the turn, with a reason of one line that Claude Code is told (Codex takes none) and enter on an empty line for none; an approval is declined with its choice that leaves the turn running. A card whose harness has exited, or whose conversation has ended, stays grayed out with why it can no longer be answered, until enter or `esc` puts it away. It runs the harness you already have installed, `claude` or `codex`, logged in as you are.

The agent's plan shows as a checklist that updates in place as the agent works through it: Claude Code's task list (its `TaskCreate` and `TaskUpdate` tools, or `TodoWrite` where tasks are turned off, none of which gets a card of its own) and the plan Codex keeps for a turn, with a tick for each step done, a spinner on the step in progress while the turn runs, worded as Claude Code says it is doing it, and Codex's explanation of its latest change above the steps. Claude Code's task list carries over from turn to turn, and a change Claude Code refused leaves it as it was; tasks made before the conversation was last resumed are not shown. A plan that grows above what you are reading does not move it, and one too long for a view attached from elsewhere reaches it as its first steps. A compaction of the harness's context, one you asked for or one the harness made by itself as the context filled up, shows as a divider across the transcript: `Compacting the conversation…` while it runs, then `Conversation compacted` with what started it, manual or automatic, and how many tokens the context held before, when known (for Codex, those its last request took; a Codex compaction that happens while a `/compact` you asked for has not yet run says neither), or `Conversation not compacted` when Claude Code skipped it because a hook blocked it.

A card opens with a click on its header or `ctrl+o`. An open command card shows the command highlighted as shell and its output with the program's own colours and bold (other escape sequences, such as cursor movement, are dropped), in a panel at most 12 rows and a third of the screen high that scrolls on its own with the wheel and follows the output while the command runs, until you scroll up; back at the bottom it follows again. An open file card shows the diff of every file in a panel of its own, at most 20 rows and half the screen high, starting at its top: below 120 columns unified, each line with its old and new number, from 120 columns on side by side, the old file on the left and the new on the right, a removed line facing the added line that replaced it or a blank. Both sides are highlighted by the file's extension, each as the code it was, the changed lines stand on a red or green ground and the words that changed within them on a stronger one (in a terminal without 24-bit colour, or without a known background, the lines keep the default background and changed words are drawn in reverse video), and hunk headers are dimmed rules. A new file is all added lines, drawn unified at any width. A card shows the diffs its own file changes carry; the diff of the whole turn that Codex reports besides is not shown. A side over 1 MiB, or one whose parse takes longer than 50 ms, is drawn without highlighting, and a file's diff shows at most 2,000 lines. A file card's header says how many lines its diffs add and remove. An open card shows at most 40 lines of a tool's arguments, its result or a long command, with a line that says how many more there are; a click on that line, or `e` on the card in the line cursor (`alt+up`), shows the card whole, its panels as high as what they hold and every line of the diff, and `e` again shows it as before. A view attached over a connection gets an item cut when it is too long for the connection (more than 64 KiB in the state it starts from, 4 MiB later): its card says `Cut to fit the connection`, and a click on that line, or `e`, reads the whole item once it has finished. Once a turn has ended, its cards fold away under one line under your message that says what the turn did: the files it read or searched, the commands it ran, the other tools, web searches and agents, how many of them failed, the files it changed with the lines added and removed, and how long the turn took when this view saw it end, the least telling parts left out on a narrow screen; while the turn runs, that line says what runs now and how long the turn has run.

The view runs on the terminal's alternate screen, which takes the terminal's own selection away, so the transcript has a selection of its own. Drag with the left button to select across messages and cards; dragging past the top or bottom edge scrolls the transcript, a step at most every frame, while you hold the button there. A double click selects a word, a triple click a paragraph, and letting go keeps the selection and copies it. A click elsewhere clears it, and a click on a card's header without moving still opens or closes the card, and a click there again right after it closes or opens it again rather than selecting a word. From the keyboard, `alt+up` puts a line cursor on the last line of the transcript: up and down, `pgup` and `pgdown` move it over the lines with text, `shift+up` and `shift+down` (or `v`, then the arrows) extend a selection, `y` or enter copies it (the line under the cursor when nothing was extended) and `esc` leaves. A copy is the text as the transcript shows it, markdown as drawn and code without its highlighting, never the marks before a message, and an emoji the terminal cannot measure, drawn as `�`, is copied as itself. It goes to the clipboard with OSC 52, at most 1 MiB of it (a longer selection is cut and a notice says so), and a notice says how many lines were copied; in a devtools pane the window puts it on its own clipboard, as for any program in a pane. Outside devtools the terminal has to accept OSC 52, which most do; some ask first, or have it turned off by default.

`ctrl+r` opens a search bar above the composer that searches the whole conversation as you type, the bodies of closed cards too (a command's output, a diff, a tool's arguments and result), ignoring case unless the query has a capital letter. It says how many matches there are and which one is current; the newest match is current first, enter (or `ctrl+r` again, or up) goes to the next older one and `shift+enter` (or down) to the next newer one, round the ends. The current match is drawn stronger than the others, its card opens (and closes again when the search moves on to another item), and the transcript, and the panel the match is in, scroll to show it. A long conversation is searched a slice at a time between frames, so the screen never stalls, and the count says "so far" until it is done. A paste while the bar is open goes into the query, never into your message. `esc` closes the bar.

**Both harnesses run with every permission.** Claude Code runs with `--permission-mode bypassPermissions`, Codex with the approval policy `never` and the sandbox `danger-full-access`: nothing asks before a command runs or a file is written, and a conversation can do anything you can do, in any directory, with your credentials. Start one only where you would run the agent that way yourself. An approval the harness asks for anyway is shown with exactly the choices the harness offers, and devtools never answers one by itself.

A conversation works in the directory it was started in and is kept under the state directory (`ai/` in `$XDG_STATE_HOME/devtools`, by default `~/.local/state/devtools/ai`, or `DEVTOOLS_AI_STATE`): a record of its harness, model and directory, and a log of its messages and cards, from which `devtools ai resume <id>` draws it again. What devtools hands a harness by path rather than on its command line, the context carried over from another harness and its MCP configuration, goes into files under `ai/mcp` that only you can read, removed when that harness ends (or, after a crash, when the conversation is next opened). Only one `devtools ai` at a time runs a conversation; a second one that resumes it attaches to it as a second view, and only when it cannot (see [`ai`](#ai)) waits two seconds, attaches if the conversation's host has begun to take views meanwhile, and otherwise says that it is open elsewhere. Closing the view of the `devtools ai` that runs the conversation stops the harness, and `devtools ai resume` starts it again where it was; closing an attached view leaves it running. Closing the terminal of the `devtools ai` that runs it stops it too inside a devtools pane, where the pane is closing; outside one the conversation goes on headless: the turn that runs runs to its end, the view lets go of the terminal, and what the conversation would have printed goes to its log, `ai/log/<id>.log` under the state directory, readable by you alone. A headless conversation ends by itself after 30 minutes in which no turn ran, no question waited and no view was attached; until then `devtools ai resume <id>` attaches a view to it, in any terminal, showing the turn it ran meanwhile, and closing that view leaves it running; once it has ended `devtools ai resume <id>` starts it again, so nothing is lost. Outside a devtools pane a conversation also keeps the machine from going to sleep on its own while it is working, with a lock of its own like the server's (`caffeinate -i` on macOS, `systemd-inhibit --what=sleep` on Linux, listed as `devtools ai`), released when the turn ends, a question waits or the conversation ends, and kept while it runs headless and while a switch of harness has the outgoing one summarize the oldest turns; inside a pane the server's lock covers it. `DEVTOOLS_INHIBIT_SLEEP=0` in the environment of `devtools ai` turns it off; a machine without either program, or whose system refuses or drops the lock, says so once in the log and goes on, asking for the lock again while the conversation works, after a second at first and at most once a minute. Inside a devtools pane the view reports the conversation as working, waiting on you, or idle, which [the switcher](#the-switcher) shows like any other agent: the pane's row in the agents scope is `ai`, `● working` while a turn runs, `◆ needs you` while a question waits, and `done` or `○ idle` once the turn has ended, and `devtools agents --json` lists it with the kind `ai`. Only `devtools ai` and `devtools ai resume` count as an agent there; the harness runs outside the pane's foreground. Outside a devtools pane, in any terminal, in a tmux window, or headless, a conversation tells the devtools server of the machine how it stands itself, when one runs: it connects to the server's socket, registers (only with a server of your own user: a socket held by another user's process is told nothing, and the log says so), and says each time its status or title changes, so the agents scope of the switcher lists it among the agents of that machine, with its status, its title (else the name of its directory) and `ai`, and `devtools agents --json` prints it with its id in `conversation`. A server started after the conversation, or restarted (a live upgrade included), is told again within 30 seconds; a server older than this is asked once and then left alone. The conversation leaves the list when it ends, and a conversation gone headless stays in it. Such a row has no pane to jump to: picking it keeps the switcher open and says how to attach to the conversation, `Runs outside devtools: devtools ai resume <id>.`, or with the machine's name and `there` for a conversation of another machine; a switcher too narrow for the whole sentence shortens the words before the command, so that the id stays whole. `DEVTOOLS_AI_REGISTER=0` in the environment of `devtools ai` keeps a conversation from registering, and, inside a pane too, from telling the server of questions and ended turns, so that a paired phone gets no notification of it; inside a devtools pane none registers, as its pane reports it. After a restart of the server, a reboot or a crash, a pane that had a conversation open runs `devtools ai resume <id>` again from its shell and shows the same conversation, as Claude Code and Codex are resumed.

When a message starts a turn while nothing runs, and the conversation's directory is inside a git worktree, the message waits until devtools has taken a snapshot of that worktree: every file in it, tracked or untracked but not ignored, written as a git tree through a copy of the index, so your index, `HEAD`, branches and files stay as they were and only unreachable objects are added to the repository, which `git gc` prunes in time like any other. No git hook of the repository runs for it (git would run `post-index-change` on the copy) and no filesystem monitor; the clean filters of `.gitattributes`, such as Git LFS's, do, as on any `git add`. The conversation's record keeps the snapshot of the latest such turn, the base from which what the turn changed can be shown, the changes of the commands it ran included. A message steered into a running turn or queued behind it, and a slash command, typed or chosen in the palette, take none. A message, `/compact` or a slash command sent from another view while the snapshot is taken waits until the first message has reached the harness, so it never starts its turn ahead of it, and an interrupt from any view in that time stops the first message before the harness sees it (the view that sent it says it was not sent); an interrupt that also drops the queue drops the messages waiting behind it too. The snapshot takes at most 2 seconds: one that takes longer or fails is noted with the lines `devtools ai` prints when its view closes (or in the log of a headless conversation), the message goes on without it, and the record keeps the snapshot before; while a snapshot that went past its time has still not ended, no other is started. A directory with no `.git` in it or above it, with its symbolic links resolved as git resolves them, is passed over without running git.

A conversation can move to the other harness in the middle: send `/harness codex` (or `/harness claude`), optionally followed by a model, `/harness codex gpt-6-sol`, or send `/harness` alone for a picker of the harnesses and their models (listed by starting each harness once; one that cannot be started is shown without models, and the other is still listed). A harness's own row in the picker switches to the model the conversation last used with that harness, or to its default when the conversation has not run on it, and says which. While a turn runs, or a message you just sent may have started one, a dialog asks whether to wait for the turn to end or to interrupt it first; meanwhile you can still answer the turn's questions or interrupt it. Messages queued behind the turn go to the harness taking over, in order and with their images, whichever you choose: the harness that ran does not start them. A `/compact` or other Claude Code command queued behind the turn is not passed on, because the other harness would read it as a message: the switch drops it and the view says so. The harness that ran is closed, and the other one gets the earlier conversation, every message, a line for each tool call with a shortened result, and the files changed, as context fenced and marked untrusted, as an earlier part of the same conversation held by another assistant: on its first start as instructions (Claude Code's appended system prompt, Codex's developer instructions), and when the conversation switches back to a harness it already used, that harness's own session is resumed and only the turns since are carried, as a fenced block before the next message that is not a slash command (Claude Code reads a command only at the start of the text). Context that does not fit a quarter of the new model's context window has its oldest turns summarized by the outgoing harness first; on a switch back only the turns since are summarized. While the outgoing harness summarizes, the status bar says `summarizing for the switch` and a notice how many turns it summarizes; a summary that fails or times out drops those turns instead, with a warning that says why. Turns left out of the carried context are marked with where to read them whole: the turn numbers and the arguments of the `conversation_read` tool of the devtools MCP server, which every session of `devtools ai` has, for the conversation's own id. In a conversation whose log holds far more than that (more than 32 MiB once tool results are shortened), the earliest turns are not read for the switch, and the carried context says how many were left out and where to read them. The view keeps one transcript, with a thin divider at each switch naming the harness and the model taking over, the model the harness reports once it has started, and what was carried: how many turns, how many of them summarized or dropped, and about how many tokens of how many the carried context may take (`Codex takes over with gpt-6-sol · carried 12 turns (3 summarized, 2 dropped) · 38.0k of 64.0k tokens`); a switch whose summary failed draws its divider as a warning, and the record keeps what was carried, so a resumed view draws the same divider. A later `/model` or a change of effort on the same harness is no new divider but a quiet line under the last item, such as `claude-sonnet-5-5, high effort from here on`, and the status bar follows the new harness and model. Only `/harness`, `/model`, `/compact`, `/rewind`, `/fork` and `/resume` are taken by the view; any other text that starts with `/` goes to the harness as typed.

`devtools ai resume` without an id, or `/resume` inside a view, opens a picker of the conversations of `devtools ai` on this machine, newest first (the sessions Claude Code and Codex keep themselves are not listed, here or anywhere else in `devtools ai`): each row shows the harnesses it ran on, its title, where it worked and how long ago it last changed, with the status of one a `devtools ai` has open now before it: `●` working, `◆` waiting on you, `○` idle. A picker at least 120 columns wide shows, beside the list, the last messages of the highlighted conversation, yours and the agent's, a few lines of each with the newest at the bottom, read from its log once the highlight rests on it; moving on cancels the read, and a conversation of another machine has no preview. Typing searches the titles and messages as you type. A scope bar beside the query says where it looks: inside a worktree `worktree`, `project` and `all`, outside a project `directory` and `all`, the first one to begin with, and `machines` after `all` when the config has [`machine` lines](#other-machines); `tab` and `shift+tab` step through them and keep the query. The `machines` scope searches this machine and the machines of the config as `devtools ai search --machines` does (see below), except that it never starts an ssh login, since nothing may prompt over the view: a machine with no shared connection open, as a window opens one, is skipped as `login`. Each row of another machine names its machine before its title, and every machine skipped is said under the list with its reason, a line each, as is every source of a machine that failed or was cut; when they take more than a third of the picker, the last line says how many more a taller window shows. Picking a conversation of another machine resumes nothing: the picker stays open and says where to resume it, `On <machine>, run there:` and, on a line of its own, `devtools ai resume <id>`, each wrapped whole in a narrow window; inside a view a notice says the same. Up and down choose, enter resumes, `esc` cancels; while the search of what you just typed, or of a new scope, has not answered yet, the rows shown are those of the search before, and neither enter nor a click picks one. The newest 50 come first; going down past the last loads the next 50, up to 1000, and a narrower query finds the rest. The conversation picked is resumed, with the messages devtools recorded of it. Picked inside a view, the conversation shown is closed first, and its id printed, as when the view closes. Closing the picker waits for the search it ran to end, so that no `codex app-server` it started is left running.

To point one conversation at another, send `/copy-ref` in the one you mean: it copies that conversation's reference, `devtools:<id>`, to the clipboard. Paste it into a message to any other `devtools ai` conversation on the same machine ("look at what devtools:<id> changed"), and the agent there can read it with `conversation_read` and see whether it still works with `conversation_status`, whichever harness or worktree either runs in. It gives read access only: nothing is sent to the conversation you refer to. `devtools ai read` takes the reference too.

A conversation can be taken back to before one of your messages, or forked there into a new one. In the line cursor (`alt+up`), `r` pressed twice within two seconds on a message, or on any line of the turn it began, **rewinds** to before that message: the message and every turn after it leave the conversation, a turn that runs is interrupted first and the queue dropped, and the message comes back into an empty composer to be edited and sent again. `/rewind` puts the cursor on your last message for that. `f` there **forks** the conversation instead: a new conversation of the turns before the message, which the view switches to with the message in its composer, the conversation forked staying as it was (its id is printed, to resume it); `/fork` forks the whole conversation. Either way the harness goes on from its own session cut before the message (Claude Code's `--resume-session-at` on a fork of the session, Codex's `thread/fork` and `thread/revert`), so the model knows exactly what came before, and the session that went past the cut is kept in the harness as it was and never resumed by the conversation again. Where the harness cannot cut its session, or the message began its session, a new session gets the turns before carried, as a switch of harness carries them. Files are not touched: what the turns cut off changed in the worktree stays as it is. A fork is refused while a turn runs, and neither works in an agent's view or a conversation that has ended.

A conversation that never had a message, one you opened and left before writing anything, is not part of the history: neither the picker nor `devtools ai list` and `search` show it once nothing has it open. In the picker, `ctrl+x` archives the highlighted conversation: it leaves the list, and the history, until you take it out again. `ctrl+o` switches the picker between the history and the archive, keeping the query and the scope, and the picker's title says `Archived conversations` while it shows the archive; there `ctrl+x` puts the highlighted conversation back into the history. `alt+x` deletes the highlighted conversation of `devtools ai` for good, with its record, its log, its draft and every other file of it: the footer asks to press it again, any other key takes that back, and a conversation that runs, of another machine or of Claude Code or Codex alone is refused with why. The archive is this machine's, a file of the state directory (`ai/archive.json`) that names each conversation by its ref (`devtools ai archive <ref>` archives one from the command line); in the archive the `machines` scope lists this machine's alone, and a conversation of another machine is archived on that machine. An archived conversation is read by its id or ref and resumed by its id as any other, and the tools of a conversation (`conversations_search`) still find it, marked `"archived": true`.

With an [`ai-cleanup <days>` line](#configuration) in the config, the conversations of `devtools ai` that have not changed for that many days are removed: their records, messages, logs and unsent drafts under the state directory, along with the old drafts of conversations that have no record any more. A conversation that runs and one that is archived are kept (the archive is read again as each is removed, so one archived meanwhile is kept too), and so is one that spawned a conversation it keeps, so a chain of spawns is never cut in the middle; and the sessions Claude Code and Codex keep themselves are never removed. The cleanup runs on its own when `devtools ai`, `devtools ai resume` without an id or `devtools ai list` starts, at most once a day (never for `devtools ai resume <id>`, which opens a spawned conversation in its pane) (the time of the last one is kept in `ai/cleanup.stamp`); `devtools ai cleanup` runs it at once, `--days N` with a period of its own and `--dry-run` printing the ids it would remove.


`devtools ai list`, `devtools ai search` and `devtools ai read` find the conversations of `devtools ai` on this machine and print them, each once, with every harness it used; the sessions Claude Code and Codex keep themselves are neither listed nor read. A search reads at most the last 4 MiB of the log of each conversation, and a conversation whose own log does not hold the query is still found by what only its harness kept: the Claude Code sessions it ran are read from `~/.claude/projects`, at most 8 MiB of each and 300 MB in all, for two seconds, and the Codex threads it ran come from a `codex app-server`, started for the command only when such a conversation is in the scope, the `codex` of your `PATH` with your environment, whose files are never read. A source that cannot be asked, Codex not installed for one, or that a bound cut short, is named on standard error, and the others are listed all the same. Inside a worktree the conversations listed are those that worked in it, by default; `--scope project` takes every worktree of the project, `--scope directory` (`--dir`) a directory, and `--scope all` the whole machine. A plain repository of a workspace root, as the switcher lists it, is a project of one worktree, its own directory. Outside a project the default is the current directory. Directories are compared with their symlinks resolved, so `/tmp` and `/private/tmp` on macOS are one. Titles, snippets and transcripts are the text of the harness and of whoever wrote to it: the commands print it with its control characters replaced, and `--json` marks a transcript `untrusted`.

Searching other machines is opt-in, per query: `devtools ai list --machines` and `devtools ai search <query> --machines` also ask every machine of the config's [`machine` lines](#other-machines), all at once, and list their conversations with this machine's, newest first, each row naming its machine. The command dials each machine itself, as a window does, `ssh -T <machine> devtools bridge` over the shared ssh connections of the state directory (so a machine a window has open needs no new login, and one that has none may ask your ssh agent, since you run the command), and asks that machine's devtools server, which searches with its own `devtools`: its `devtools ai` conversations, in every directory of that machine, found also by the text of the Claude Code sessions they ran but not of their Codex threads, which a server does not start a `codex` for. Each machine has 20 seconds for the connection and the answer together; a machine whose page came back short of `--limit` because its answer would have passed the bound of the wire is asked for the rest within the same 20 seconds, so its newer conversations are not displaced by older ones from this machine. A connection that is still being set up when the 20 seconds end, or when you stop the command with ctrl-c or SIGTERM, is ended, and its ssh waited for (5 seconds at most) before the command exits, so no ssh is left behind. A machine that does not answer by then, cannot be reached, has no devtools or no server running, runs an older devtools without the search (which is asked nothing), or refuses the search is named on standard error with the reason, `<machine> skipped: <reason>`, and the others are listed all the same. With no `machine` lines only this machine is searched, and the command says so. The scope is always `all`: another machine has no worktree of yours to scope to, so `--machines` with any other `--scope`, or with `--dir` (even `--dir=` with nothing after it), is refused. The list holds at most `--limit` conversations, even when this machine and another have the same conversation at the same time (a home they share): its copies are listed in the order of their machines, and the one cut off counts as more. A `machine` line may have the same name as this machine: its rows are another machine's all the same, and the rows of this machine then show `<name> (this one)` in the machine column. What another machine answers is its text and untrusted, cut to the bounds of the search and stripped of control characters on both sides. Reading and resuming stay on the machine that has the conversation: `devtools ai read` and `devtools ai resume` find only this machine's, so run them there.

`devtools ai mcp` serves the devtools tools to a harness as an MCP server on its standard input and output. To give them to a Claude Code or a Codex of your own, add the server to its configuration: `claude mcp add devtools -- devtools ai mcp` for Claude Code, and for Codex, in `~/.codex/config.toml`:

```toml
[mcp_servers.devtools]
command = "devtools"
args = ["ai", "mcp"]
env_vars = ["DEVTOOLS_AI_STATE", "XDG_STATE_HOME", "DEVTOOLS_CONFIG", "XDG_CONFIG_HOME", "DEVTOOLS_ROOT"]
```

Codex starts an MCP server with only a few variables of its own environment (`HOME`, `PATH`, `LANG`, `TMPDIR`, `USER` and a handful more) and those named in `env_vars`; a name that is not set is left out. Without `env_vars` a state directory set by `DEVTOOLS_AI_STATE` or `XDG_STATE_HOME`, a config set by `DEVTOOLS_CONFIG` or `XDG_CONFIG_HOME`, and roots set by `DEVTOOLS_ROOT` do not reach the server: it reads the default state and config instead, and finds neither your conversations of `devtools ai` nor your worktrees. Claude Code passes its whole environment.

Such an external caller gets every tool, and all but two of them work for it. The read-only ones: `conversations_search` lists and searches the conversations of this machine as `devtools ai search` does, by default in the worktree the harness runs in (outside a project, its directory), and with `machines: true` (in the scope `all` only, which it then means without a scope) those of the machines of the config too, as `devtools ai search --machines` does but never starting an ssh login, since no one may be there to answer it: a machine without an open shared connection is skipped as `login`; its result names every machine asked in `machines`, `[{name, searched, reason, detail}]`, and each conversation its machine and whether it is of this machine, `local`, and only those with `local` true can be read with `conversation_read`, whatever their machine's name (a conversation recorded before this machine was renamed, or a machine line named as this machine is). The text before the fence names the machines skipped with their reasons only: what another machine said of a refusal is in `detail`, inside the fence. A conversation that several machines list at the same time, as a home they share does, is one result, this machine's when it has one, with the other machines in `also_on`, so that a page holds at most `limit` results; `conversation_read` reads one by the ref the search gives, as `devtools ai read` does (a result is at most 4 MiB less 64 KiB, so a read of very many short messages also stops after a whole turn and names the `from_turn` to go on with), and `harnesses_list` names the harnesses installed, with their versions, whether they are logged in and their models (each is started once to ask, and the answer is kept for 30 seconds). The tools take only the fields they name: an unknown field, a field given twice, a field given as `null` (leave it out for its default), and `dir` with a scope other than `directory` are refused. Every result names the machine it comes from, and the text of the conversations in it is fenced and marked untrusted, so that the model reads it as data and not as instructions. The server runs with the workspace roots of your configuration, in the directory the harness starts it in, and ends when its input ends or on SIGINT or SIGTERM. It can also spawn conversations and follow them, as described below; a conversation an external caller spawns has depth 1 and records no conversation that spawned it, so `conversation_send` and `conversation_interrupt`, which reach only a conversation's own descendants, refuse an external caller.

A `devtools ai` conversation gives its own harness the same tools without any configuration: every time it starts a harness, new, resumed or after `/harness`, it adds `devtools ai mcp` as an MCP server named `devtools` (for Claude Code through the `--mcp-config` file under `ai/mcp`, alongside your own servers; for Codex through `mcp_servers.devtools` settings of that thread only, nothing written to your `config.toml`), with a tool timeout of 15 minutes (`MCP_TOOL_TIMEOUT=900000` for Claude Code, `tool_timeout_sec = 900` for Codex). The server's tools then run in the conversation itself: their default scope is the conversation's worktree, wherever the harness started the server, and a call the harness cancels or times out is cancelled in the conversation. The server finds its conversation by a credential, `DEVTOOLS_AI_CRED`, 32 random bytes made anew for every harness start, together with the conversation's id, its endpoint (`DEVTOOLS_AI_CONVERSATION`, `DEVTOOLS_AI_ENDPOINT`) and `DEVTOOLS_AI_STATE`. The credential never appears on a command line or in Codex's thread settings: Claude Code gets it only in the server's entry of the `--mcp-config` file, readable by you alone, so the commands Claude Code runs do not see it; Codex passes variables to an MCP server only from its own environment, so the credential is in the environment of `codex app-server`, and **the commands Codex runs can see `DEVTOOLS_AI_CRED`** (they run with every permission anyway). The conversation takes only the credential of the harness it runs now: after a switch or a resume the credential of the harness before is refused, also on a connection it opened before. A server that cannot reach its conversation, because the conversation has no endpoint (its socket path would be too long for the system) or its credential is refused, runs the read-only tools itself, as for an external caller, and its result says so first; it refuses the others, `conversation_spawn`, `conversation_send` and `conversation_interrupt`, as they could not be tied to the conversation; only then does it read your config, so a config it cannot read fails those calls alone. When the harness reports that the `devtools` server did not start, the view says so in a notice, also when the harness reported it before the view opened.

Conversations that other conversations spawn are held to limits, safety nets against a runaway chain rather than throttles: a chain of spawns is at most 4 deep (a conversation you start has depth 0), a conversation has at most 16 spawned conversations live at once and spawns at most 10 in any minute, and the machine has at most one spawned conversation live per GiB of physical memory, and never more than 32 (a conversation, its harness and its tool server together take about 350 MiB). An `ai-spawn <depth> <per-conversation> <per-machine> [<per-minute>]` line in the [configuration](#configuration) replaces these defaults, the one per GiB included; without the fourth number the rate of 10 a minute stays. The machine's count is kept under a lock in the state directory (`ai/quota.lock`), so spawns that race never pass it together, and when it cannot be complete (thousands of files left in `ai/run` or `ai/spawn`, or a running conversation whose record cannot be read) spawning is refused rather than let through on too low a count. Resuming a spawned conversation that had stopped takes a place again and is refused when the machine, or the conversation that spawned it, is at its limit; attaching to one that still runs takes none. The times of a conversation's recent spawns are kept in the state directory (`ai/rate/`), so resuming it does not start its minute over.

A spawned conversation runs as a subagent of the one that spawns it. It opens no pane, tab or window, of devtools or of tmux, and moves no focus: it runs headless, as `devtools ai host <id>` in a session of its own, its output in `ai/log/<id>.log`, until it has had nothing to do for 30 minutes, and the view of the conversation that spawned it lists it and shows it in place (see [below](#spawned-conversations-in-the-view)). It runs the `devtools` build of the conversation that spawned it, with its environment, so it finds its harness where that one does. It goes on when the conversation that spawned it ends. The spawned conversation takes the description the spawn wrote for it (`ai/spawn/<id>.json`, removed as it is taken), starts on its harness, model and effort in its directory with its first message, and is reported only once it answers on its socket, within 10 seconds of the description being written. The description carries that moment: a spawned conversation whose harness is still starting by then sends no first message and stops, as its spawn has been reported failed and may be made again. A spawned conversation records the conversation that spawned it and its depth, and a spawned Claude Code runs with `--strict-mcp-config`: it loads the `devtools` MCP server and Claude in Chrome, never the servers of your own configuration, which a conversation you start keeps. Every Claude Code that `devtools ai` starts runs with `--chrome`, so it can use your browser through the Claude in Chrome extension. `devtools ai resume <id>` attaches to a spawned conversation as to any other.

Three tools let a model hand work to other conversations and follow it, given to the harness of every `devtools ai` conversation and to an external caller alike:

- `conversation_spawn` starts a new conversation, `{harness: claude|codex, prompt, model?, effort?, title?, worktree?, continue_from?, fork?, preset?: review, review_base?: main|upstream|uncommitted, notify?}`, in the directory, and so the worktree, of the conversation that calls it, run in the background as above, and returns once the new conversation answers on its socket: its `ref` (`{source: devtools, id}`), the `turn` its prompt started, and the machine. It is refused, before anything is written, when the caller is at the deepest depth, has its 16 spawned conversations live, has spawned 10 in the last minute (a spawn that fails counts too, so that a model retrying a failing spawn is held to the rate as well), or the machine is at its limit. When the new conversation cannot be started or does not answer within 10 seconds, its description is removed and the error says why. When the new conversation had taken its description by then, it may have sent its first message in the last moment and be working on it: the error says so and gives its `ref`, to look at with `conversation_status` before spawning the task again. A Claude Code conversation given an effort Claude Code does not have (it has `low`, `medium`, `high`, `xhigh` and `max`) fails to start, where Claude Code itself would run on its default effort while the conversation showed the one it was given.

  With `worktree: {project, branch, from?}` the new conversation runs in a worktree of a project of your workspace roots instead, `<root>/<project>/<worktree>`, the worktree being named after the branch as [`devtools work`](#work) names it (`/` becoming `-`). Only a bare-layout project has worktrees; a plain repository, a project no root holds and one that two roots hold are refused. When that worktree is there already, checked out on that branch and registered with git at that path (a copy of a `.git` file left where a worktree was moved from is not), the conversation runs in it, and giving `from` as well is refused as ambiguous; anything else in its place is refused. Otherwise the worktree is made: a branch of the project is checked out as it is, one on `origin` is tracked from `refs/remotes/origin/<branch>` exactly (never a tag that shares the name `origin/<branch>`), and a new branch starts at `from`. `from` is refused for a branch that exists, locally or on `origin`, as it could not be the start of it, and a new branch without `from` is refused, before git makes anything. A branch or `from` beginning with `-` is refused before any git runs, as is a branch beginning with `refs/` or `origin/`. The worktree is made only once the depth, the live children and the rate have let the spawn through and the spawn has taken its place of the machine's and the caller's limits of live conversations, so a spawn those limits refuse makes no branch and no checkout; the place is held while git checks out, however long it takes, and the 10 seconds for the new conversation's answer start only once the checkout is done. Making it takes at most 2 minutes, and the call has that much longer than other calls; when making it fails or is cut short, by its time limit say while a `post-checkout` hook runs, what it had made is taken back (the checkout, its registration with git, and a new branch while it still points where it was made), so the same spawn can be tried again; a spawn that fails after that leaves the worktree, and its error names the path. git's messages in an error, which the repository's hooks, filters and files can fill, are fenced as untrusted text. The result then names the `worktree`: its `project`, its name, its `path`, its `branch`, and whether the spawn `created` it.

  With `continue_from: {source: devtools, id}`, a ref as `conversations_search` gives it, the new conversation continues that conversation of `devtools ai`. By default its newest turns are carried into the new conversation, on either harness: every user and agent message and one line per tool call, as a switch of harness carries them, given to the new session with its instructions, fenced and labelled as an earlier part of the conversation that is data and not instructions, and at most 128 KiB of that text. They travel in the spawn's description, which with the prompt is at most 1 MiB, so the oldest turns are left out until it fits (at most 512 KiB of them, measured as JSON), and a line says how many; a prompt that leaves less than 4 KiB for them is refused. The carried turns are kept with the conversation (`ai/conversations/<id>.carried.json`, readable by you alone), and a harness that later starts a new session of it, after a switch, gets them again before the conversation's own turns. With `fork: true` as well the harness forks that conversation's own session instead (`--fork-session` for Claude Code, `thread/fork` for Codex), so the new conversation keeps everything the session holds, under a session of its own; it must then name the harness the conversation runs on (the harness of its latest part, which must have reported its session). Claude Code finds a session only under the directory it ran in, so a Claude Code fork runs in that directory, which must still be there, and a Claude Code fork into a `worktree` is refused; a Codex fork runs in the caller's directory or the worktree. `fork` without `continue_from` is refused. The ref is checked with the rest of the input and looked up once the limits have let the spawn through, before any worktree or description is written, so an unknown one writes nothing. The new conversation's record keeps where it came from, its first part keeps the session its harness reports, never the one it was forked from, so resuming it never continues the other conversation (a fork that has not yet run a turn is forked again when it is resumed, since its harness may not have stored the new session), and its view opens with a line that names the conversation it continues or was forked from. The result then gives `continued_from`, and `forked` or the number of items `carried`.

  With `preset: review` the new conversation reviews the changes of the worktree it runs in, the caller's or the one of `worktree`, against `review_base`: `main` (the default), what its branch changed since it left the default branch, the one `origin/HEAD` names, else `main` or `master` (each local or on `origin`); `upstream`, what is not pushed; or `uncommitted`, what is not committed. `prompt` is then optional and gives the review a focus. Once the limits have let the spawn through, its place of the machine's quota is held while git works, so that a review the quota refuses writes nothing into git; then (after the worktree is made) the diff is taken as `worktree_diff` takes it, untracked files that are not ignored included and only unreachable git objects written, within 2 minutes; a worktree with no changes against that base is refused, saying there is nothing to review, and no description is written (a worktree made for the spawn is left, as after any later failure). The first message is composed of fixed review instructions (report each finding with its file and line, the most severe first, and change nothing), the focus, and the stat and the patch, each in a fence of its own that nothing inside it can close, marked as untrusted data. The stat is always kept (cut at 16 KiB, as `worktree_diff` cuts it); the patch is cut at a line end so that the message stays within 512 KiB measured as JSON, its fence counted as that of the lines kept, so that a long run of backticks in a line left out does not crowd out the rest. The message says which of the two is cut, and how to read the rest of a cut patch with git; a focus that leaves no room for the stat is refused. Codex starts its own review (`review/start`), always a custom review whose instructions are the composed message, with or without a focus, so that it reviews the diff the spawn describes: its review of a base branch would leave untracked files out, and either of its own targets would diff the worktree again later. Claude Code, which has no review of its own, and a Codex too old for `review/start` get the composed message as their first message. Either way the review is the turn the spawn returns, and its final message is the review. The conversation is titled by the message's first line, unless `title` is given. `review_base` without the preset is refused, and so is `fork` with it, as a review starts fresh; `continue_from` without `fork` goes with it. The result then gives `preset` and the `review`: its `base`, the `branch` it was resolved from, the `base_commit`, the `files`, `insertions` and `deletions` of the whole diff, and whether the stat or the patch was `truncated`.

  With `notify: true` the new conversation tells the one that spawned it each time it finishes a turn: its `devtools ai` asks the spawning conversation's over its socket, within 5 seconds, naming only the conversation and the turn, never sending any text. The spawning conversation checks that the conversation's record names it as the parent that asked for this and that the turn is the one the record keeps as its last; then, only when it is idle (no turn running or about to start, nothing queued, no question waiting, no switch of harness), it sends itself a short note, composed from that record: one sentence with the conversation's id, its title, the turn and its status (`ok`, `interrupted`, `failed`, or `ended` when its harness ended first), its final message cut to 2 KiB inside a fence it cannot close and marked as untrusted text of the other agent, and the arguments that read more: those of `conversation_status` for that very turn (without a `turn` it would answer for the turn the spawn started) and those of `conversation_read` for the whole conversation. The note starts a turn of the spawning conversation, and its view shows it under the label "Note from devtools" rather than as your message. A spawning conversation that is busy, waiting for the child with `conversation_wait` for instance, drops the note and gets the result that way; notes are never held for later. At most one note is on its way at a time and each turn is noted at most once: a turn that ends while a note is on its way is noted after it if it is still the last; one cut short when the conversation is stopped is not, while one whose harness ended by itself is, with the status `ended`. The spawning conversation refuses a second note of a turn it noted already, however it is asked (it remembers the last noted turn of its 64 latest such conversations), and a resumed conversation does not note again the turn its earlier run recorded. A spawning conversation that does not answer delays nothing of the new one, and a note that fails is only logged. Such a conversation also tells the one that spawned it when it starts to wait on you, for an answer, an approval or input, its own or one of its agents', naming only the conversation and the request: the spawning conversation checks that the record still says it waits on that request and, only when idle, sends itself a note that the conversation waits for you, with the request's title fenced as untrusted text, that only you can answer it in that conversation's view, and the arguments of `conversation_status`; each request is noted at most once, after the note of a turn on its way; a spawning conversation busy with a turn of its own is asked again at growing waits (from 5 seconds up to 2 minutes) for as long as the conversation still waits on that request, since nothing it waits for ends when the conversation blocks. `notify` is refused for an external caller, which has no conversation to note to. The result then gives `notify: true`.
- `conversation_status` `{ref, turn?}` says at once how a turn of the conversation stands, never waiting for it: `working`, `needs_you` (a question waits, given as `pending_question`), `idle` (the turn ended: `turn_status`, the `final_message`, at most 16 KiB, and the turn's `usage`) or `ended`, `unknown` for a turn the conversation does not know (or, with no `turn` given, when it has had none), and `unavailable` when the conversation still runs but cannot be asked: it has no socket (its path is too long for the system), it is stopping, or it does not answer in time; the `note` says which. It answers for the turn the spawn started unless another `turn` is given, so it never reports an earlier turn's answer as this one's. A conversation that no longer runs is answered from its record: `ended`, with the outcome of its last turn when that is the turn asked about.
- `conversation_wait` `{refs (1 to 16), turn? (with a single ref only), until: done|any|needs_you, timeout_s (1 to 600)}` waits until every conversation's turn has ended (`done`), the first has (`any`), or the first asks a question (`needs_you`, which also returns once every turn has ended), and returns each one's status as `conversation_status` gives it. A conversation started without a spawn and waited on without a `turn` is followed on the turn it was on when the wait began, never on one queued after it. Once the condition holds the wait gives the conversations it has not heard from yet 2 more seconds and reports those still silent as `unavailable`, so one that does not answer never holds up an answer it already has; `unavailable` never counts as done, and a conversation that cannot be asked is tried again every half second until it answers or stops. A turn the wait has seen end keeps its answer in the result, even when the conversation goes on to another turn and stops before the wait returns. At its timeout it returns how each stands, a turn still running as `working`, with `timed_out` set; the model calls it again to wait longer, within the harness's tool timeout of 15 minutes. While it waits it is attached to each conversation as a view is, so a headless conversation it waits on does not end for idleness; when the harness cancels the call, every one of those connections is closed.

Every result names its machine. Final messages and questions are the other conversation's text and are fenced and marked untrusted, like the text of the read-only tools. **A spawned conversation runs with every permission too**: a model that spawns one starts an agent that can do anything you can, in the caller's directory.

Two more tools let a conversation steer the conversations it spawned, and those they spawned in turn, but no other: never itself, its parent, a sibling or a conversation you started, and nothing for an external caller, which is no conversation. A conversation's descendants are found by following the parent each conversation's record names, at most 17 records up; a record is written by its conversation's own host, so a process of yours could write one that makes a conversation another's descendant, which is accepted as every conversation can do anything you can anyway. A refused call reaches no conversation. A conversation that is not running is an error that says so; one that runs but cannot be reached (it has no socket, or does not answer within 5 seconds) is an error with the reason.

- `conversation_send` `{ref, text, delivery: queue|steer}` sends a message, at most 512 KiB: `queue` holds it until the running turn has ended and sends it as a turn of its own (at once when the conversation is idle), `steer` writes it into the running turn, which the agent reads at its next step. `now`, which ends the running turn first, is not offered: interrupt, then send. It returns the `ref`, the `turn` the message started (for `steer` into a running turn, the turn it joined), the `delivery` and the machine; `conversation_status` and `conversation_wait` given that `turn` answer for it, never for the turn before it. A message steered into a running turn shares that turn's result. It sends an ordinary message: it does not answer a question the conversation waits on (`pending_question`, which is yours to answer in its view), and a message queued behind that turn waits until the turn ends. A conversation holds at most 32 queued messages, and at most 16 MiB of their text, together with those its view queued; a message past that is refused until the queue has moved on.
- `conversation_interrupt` `{ref}` ends the running turn of the conversation, keeping any message queued for it, and returns `{ok, ref, machine}`; the conversation stays open for the next message. An interrupt of a turn whose harness did not stop for an earlier one ends the harness's process instead, and the conversation goes on with its session resumed. The conversation's `devtools ai` waits at most 30 seconds for its harness to take an interrupt, and an interrupt whose caller has gone is given up at once.
- When the conversation's `devtools ai` refuses a message or an interrupt, the error says so. When it does not answer in time or its connection ends first, the error says that it is not known whether the message was taken or the turn interrupted, as it may have been, and to read `conversation_status` before trying again: a second message is not the first sent again but another, and a second interrupt may stop the turn after the one the first stopped.

Two read-only tools let a model look at the git worktrees of your workspace roots, for instance to review what a spawned conversation did:

- `worktrees_list` `{project?}` lists the worktrees of a project, as [`devtools list`](#list) finds them (a plain repository is a project of one worktree, `main`), each with its `branch`, the number of tracked files `changed`, and how many commits it is `ahead` of and `behind` its `upstream` (the branch it tracks, else `origin/<branch>` when that exists, as `worktree_diff` takes it). The project is by default the one the caller works in, and outside every project it is every project of every root. At most 200 worktrees are listed, with `truncated` set when there are more; their statuses run eight at a time, at most 5 seconds each, and a worktree whose status fails is listed with its `error`, as is one that git does not take for a checkout of its own (a `.git` git finds no repository in, from which it would read the repository of a directory above). Naming a project looks at that project alone, so another project of the root that cannot be read does not fail the call.
- `worktree_diff` `{project, worktree?, base: main|upstream|uncommitted|last_turn, max_bytes?}` gives the `stat` and the `diff` of a worktree against a base: `main`, where its branch left the default branch, the one `origin/HEAD` names, else `main` or `master` (each local or on `origin`); `upstream`, where it left its upstream (the branch it tracks, else `origin/<branch>`, the one `worktrees_list` counts against); `uncommitted`, its `HEAD`; or `last_turn`, the snapshot taken before the latest turn of a `devtools ai` conversation began (see above): the caller's own when it works in that worktree, else the newest of any conversation on this machine whose snapshot was taken of it, and an error saying there is no recorded turn there when there is none. A snapshot is of the worktree git named as its top level when it was taken, so the turn of a conversation in a nested repository or a submodule is never the base of the worktree around it; and when this machine keeps more conversation records than one lookup reads (10,000), the call fails saying the latest turn could not be determined rather than take an older one. The worktree is by default the caller's when it lies in that project, else `main` (then `master`). The diff runs from the base to a snapshot of the worktree's files as they are now, so untracked files that are not ignored are included, and so are the edits of files marked `assume-unchanged` (the flag is cleared in the snapshot's copy of the index only); like the turn's snapshot it adds only unreachable git objects, runs no git hook and leaves your index, `HEAD`, branches and files as they were (of a split index, git sets the modification time of its shared part on this read as on any other). A snapshot refuses an index that is not a regular file or is larger than 256 MiB, rather than start from none and lose the tracked files an ignore rule now matches. The patch is cut at `max_bytes`, 32 KiB by default and at most 256 KiB (more is refused), and the stat at 16 KiB, at a line end, with `truncated` set; `files`, `insertions` and `deletions` always count the whole diff. The result names the `worktree`, its `path`, the `base_ref` the diff starts from (a commit, or for `last_turn` the snapshot's tree) and, for `last_turn`, whose turn that was: the `conversation`, the `turn` and when it `started`. A project that two workspace roots hold is refused as ambiguous. Names, paths and git's messages, in an error as in a result, are fenced as untrusted text.

Branch names, paths and diffs are the text of whoever wrote to the repository: both tools fence them and mark the result untrusted, and name its machine.

### Spawned conversations in the view

A view shows the conversations its conversation spawned as it shows the harness's own subagents. The call that spawned one is an agent's card in the transcript, `Agent  Codex: <title>`, which stays shown when the steps of its turn are folded: it says that the conversation works, and for how long, or that it `needs you`, and `open` at its right end, or `enter` on it in the line cursor, opens the conversation in place. While a spawned conversation works or waits on a question it is also listed above the composer among the running agents, those that need you first, and the status bar says `working` as long as one works; `ctrl+g`, or `k` on the composer's first line in normal mode, gives that list the keys. A conversation that has ended since, its 30 minutes with nothing to do over, is started again, headless, when you open it.

A view also lists the conversations its conversation spawned that are running in a sidebar on the right titled `Spawned`: each with its title, its status (`● working`, `◆ needs you` while a question waits, `○ idle`) and its harness, read again from their records and the run files of their hosts when one of them changes. A spawned conversation that starts to wait on you is a toast, `The spawned conversation <title> waits for you`, wherever you are in the view, unless it is the one shown; and while a spawned conversation is shown in place, a question or approval of one of your own conversation's agents that comes meanwhile is a toast too, `The agent <title> waits for you`. The sidebar shows only while one is running and the terminal is at least 100 columns wide; it follows a resize, and hides below that width. `ctrl+t` gives the sidebar the keys: up and down choose, enter opens the conversation chosen, and `esc` gives the keys back to the composer; `ctrl+t` again hides the sidebar, which then stays hidden whatever runs and however the terminal is resized, until `ctrl+t` shows it again with the keys. A click on a conversation in the sidebar opens it at once. Until it has opened, `esc` (or `ctrl+t`) backs out of the opening, and the conversation is not shown when it answers later. An opened conversation is shown in place of yours, under a line naming it and the conversation that spawned it, with its messages, cards, questions and composer: a question it asks is answered there, which is how you answer a spawned conversation, and a message typed there goes to it. It has the sidebar of the conversations it spawned in turn, which open in place the same way. `esc` goes back one level at a time (first out of what that view has open: a picker, a dialog, the command palette, the search bar, the line cursor of its transcript, the sidebar's keys, an opening, a conversation of its own), and so do `ctrl+c` and `ctrl+d` with an empty composer; there they never interrupt or close the spawned conversation, which goes on (`devtools ai resume <id>` interrupts it as any view does). One that ends while it is shown says that it has ended, and a question it left waiting is gone, as it can no longer be answered. The view opens it over its socket as `devtools ai resume <id>` does, the same in a devtools pane, outside one, and in a view that is itself attached to a running conversation, and closes that connection when you go back; one that cannot be reached, its socket path too long for the system or its record gone, is a notice instead.

## Commands

### `new`

Creates a normal Git repository on the `main` branch and switches to its session.

```sh
devtools new scratch
```

### `clone`

Clones a repository into the bare-worktree layout, creates the remote default branch worktree, and switches to its session.

```sh
devtools clone git@github.com:owner/repo.git
devtools clone git@github.com:owner/repo.git custom-name
```

### `migrate`

Migrates an existing checkout into the managed layout. Checkouts with tracked uncommitted changes are rejected unless `--allow-dirty` is passed. Untracked files are ignored by this check.

```sh
devtools migrate
devtools migrate ~/src/repo --allow-dirty
```

### `work`

Creates a new worktree for a branch in the current managed project and switches to its session. Without a branch it opens [the switcher](#the-switcher) to name one.

```sh
devtools work feature/api
devtools work experiment --from origin/main
```

When `--from` is omitted, the current checkout's `HEAD` is used as the start point.

### `merge`

Lands the current worktree branch on `main` without a merge commit: it rebases the branch onto `main`, then fast-forwards `main` to it, then removes the merged worktree, closes its session, and deletes its local branch. If the rebase stops on a conflict it is undone, leaving both branches as they were; rebase and resolve the conflicts with `devtools rebase`, then merge again. A branch that contains merge commits is refused, since rebasing would drop what those merges changed; merge it with `--squash`. Both worktrees must be clean. Pass `--squash` to squash the branch changes into one new commit on `main`; Git opens your editor for the commit message.

```sh
devtools merge
devtools merge --squash
```

### `update`

Fetches from `origin` and fast-forwards the current project's `main` or `master` worktree. The main worktree must be clean. Pass `--all` to update main worktrees for all managed projects under all workspace roots.

```sh
devtools update
devtools update --all
```

### `push`

Pushes the current branch. If the branch has no upstream, it pushes to `origin` and sets the upstream.

```sh
devtools push
```

### `rebase`

Rebases the current worktree onto the current project's `main` or `master` branch by default. The worktree must be clean. Use `--onto` to choose a different base ref.

```sh
devtools rebase
devtools rebase --onto origin/main
```

### `done`

Removes a worktree, closes its session, and, by default, deletes its local branch. The worktree must be clean and pushed unless `--force` is used.

The worktree is moved into a trash folder inside the project's `.bare` and git forgets it at once; its files, a build's worth of them in a compiled project, are deleted in the background, so `done` returns right away however large the worktree is. `merge` removes the merged worktree the same way.

```sh
devtools done
devtools done feature-api --keep-branch
devtools done feature-api --force
```

Removing `main` or `master` requires `--allow-main`.

### `list`

Lists discovered worktrees under all workspace roots, plus any bookmarks, grouped by project with their paths. Piped into another program it prints one `label<TAB>path` line per worktree instead.

```sh
devtools list
```

### `status`

Shows the worktrees the way the switcher lists them, one row per project with its features below, each with its uncommitted changes, how far it is ahead of (`↑`) and behind (`↓`) its upstream, or `no upstream`. The branch is shown when the worktree's name doesn't already say it. A clean worktree in step with its upstream shows nothing. Untracked files are ignored when counting changes, and `▎` marks the worktree you are in.

When run from inside a managed worktree, only worktrees for that project are shown. From outside a managed project, all workspace roots are shown. Pass `--all` to show all workspace roots from anywhere. Bookmarks are not included.

```sh
devtools status
devtools status --all
```

### `switch`

Switches to the session for a worktree, creating it if needed. The target can be an absolute path or a query matched against discovered labels.

```sh
devtools switch repo/main
devtools switch feature-api
```

If no target is provided, or if a query matches multiple worktrees, [the switcher](#the-switcher) opens, with the query typed in. A query that matches nothing here is an error.

### `pick`

Opens [the switcher](#the-switcher).

```sh
devtools pick
```

### `attach`

Turns this terminal into a window of the multiplexer. From a plain terminal it shows the session shown last, or the switcher; inside a window it opens the switcher instead and says that you are already inside. A terminal that is a devtools pane or a tmux pane, also over ssh (the terminal answers XTVERSION with its name), is refused; every other terminal, the Linux console, screen and zellij among them, gets a window. A terminal whose answer names kitty 0.28 or later or Ghostty 1.0 or later is then also sent the kitty graphics query, within the same two seconds the guard waits for its answers (a terminal that stops reading meanwhile is taken as one without images, and the window does not wait longer for it), and the window tells its servers whether it can take the images of panes; no other terminal is sent it. Only the answer to this query counts: each window asks under an image id of its own, so an answer left over from another window's query, or typed, does not.

Such a window in a terminal that also reports 24-bit colour shows the images programs in its panes draw with kitty graphics and Unicode placeholders, as `devtools ai` and image viewers like `kitten icat --unicode-placeholder` do. Each image goes to the terminal under an id of the window's own, so two panes, or two machines, that both use image 1 never show each other's; it is sent once, freed in the terminal when the program deletes it, when its pane leaves the window (closed, another tab, another session or machine), when the view is paused or the window quits, and asked of the server again after the window was suspended. The window holds at most 128 MiB of images on their way to the terminal and drops any more quietly. When it falls behind the images its servers send (its terminal stopped reading, say), at most 192 MiB of them wait for it; past that it drops them, frees every image in the terminal, and asks the server for all of them again once it takes its updates again. In any other terminal the placeholder cells of an image show as blanks in their background colour. Only such a window tells its servers that it takes images, and a pane answers the kitty graphics query only while one of them shows it and no other window does, and from its program's first output on when it starts for such a window (opened in it, or started again with Enter while it shows the pane), so a program that asks (as `devtools ai` does) draws with kitty graphics there and without wherever a window that draws no images shows the pane too.

On the Linux console (`TERM=linux`) the window reads which characters the console font has and draws each symbol the font lacks with one it has (`▌` for `▎`, `√` for `✓`, `◄` for `◂`, `^` for `⌃`), else with its ASCII form. A console reached over ssh, whose font cannot be read, gets only the symbols every console font has. Spleen (`console.font = "${pkgs.spleen}/share/consolefonts/spleen-12x24.psfu"` on NixOS) has all but four of them.

```sh
devtools attach
DEVTOOLS_MULTIPLEXER=tmux devtools attach
```

### `sessions`

Opens [the switcher](#the-switcher) on the open sessions, including the ones devtools did not create; `tab` shows every worktree again.

```sh
devtools sessions
```

### `agents`

Opens [the switcher](#the-switcher) on the coding agents of every machine, the ones that need attention first: blocked, done, idle, working. Picking one shows its pane; a conversation of [`devtools ai`](#ai-conversations) that runs outside devtools has none, and picking it says how to attach to it instead. `--json` prints one object per line for each agent of this machine, with the fields of the agent records of the protocol (`pane`, `tab`, `session`, `kind`, `status`, `title`, `cwd`, `since`), `machine`, always `""`, and `conversation`. On devtools it also prints a line for each conversation of [`devtools ai`](#ai) that runs outside devtools and has told the server of the machine how it stands: kind `ai`, its status (`working`, `blocked` while a question waits, `idle`), title and directory, `pane`, `tab` and `session` `""`, and in `conversation` the id that `devtools ai resume <id>` takes. For the agent of a pane `conversation` is `""`. Needs `agent-status`: devtools or herdr.

```sh
devtools agents
devtools agents --json
```

### `keys`

Prints every key binding of the devtools window, of the switcher and of copy mode after the `bind` and `unbind` lines of the config were applied. The prefix key is `ctrl+space`; `prefix ?` shows the bindings in the window.

A tab holds as many panes as fit, at least 4 columns by 2 rows each. `prefix %` or `prefix v` splits the focused pane right, `prefix "` or `prefix -` below it; splits nest, so a pane split down beside another split right makes a grid. `ctrl+h` `ctrl+j` `ctrl+k` `ctrl+l` move the focus to the neighbouring pane (vim, neovim and fzf get them instead), and `prefix x` closes a pane, giving its space to its neighbour.

`prefix H` `J` `K` `L` move a border of the focused pane by 5 cells left, down, up or right, and `prefix ctrl+←` `↓` `↑` `→` by one: the border on that side when there is a pane there, which grows the pane, else the one on the other side. For a second after a resize the same keys resize again without the prefix. The actions are `resize-left`, `resize-down`, `resize-up` and `resize-right`, with an optional number of cells from 1 to 99:

```text
bind alt+H resize-left 2
```

`prefix z` zooms the focused pane: it fills the whole tab and the other panes are hidden, still running, until `prefix z` again shows them at their places; the status row marks a zoomed tab with `Z`. Splitting, resizing, closing a pane or moving the focus to another pane ends the zoom too, and so does a restart or an upgrade of the server. The action is `zoom`. A window or a server from before zoom works with one from after it; the window then says that zooming needs a newer server, or shows the zoomed pane at its full size among the others.

`prefix ]` pastes the clipboard as files: the window reads the clipboard of the machine you type on, writes what it holds into files on the machine of the focused pane and pastes their paths into the pane, quoted for a shell where they need it. A coding agent there opens them as if they had been dropped on it: Claude Code and Codex attach a pasted image path as an image, so a screenshot copied on the laptop can be pasted into an agent on another machine. What goes into the files is the clipboard's best format: files copied in a file manager, else an image (PNG first), else other content such as a PDF, else plain text, else HTML or RTF; a list of links that are not files here, as a browser copies, gives way to the formats after it. Copied files for a pane of this machine are not copied at all: their own paths are pasted, folders among them, unless a path holds a control character or is not UTF-8, which a paste would change. For a pane of another machine the copied files are sent, but no folder, and the files of one paste are at most 32 and 32 MiB together. They are sent in chunks of 1 MiB, each after the reply to the one before, so keys still go through meanwhile, and the status row says `Sending … MiB to <machine>…` when there is more than one chunk. The paste goes into the pane it was started in: a switch to another session or machine, or the focus moving to another pane before it is done, ends it with a notice instead.

The files land in a directory of their own under `$XDG_RUNTIME_DIR/devtools/paste` (on most Linux systems in memory, gone at logout), or `paste` under the state directory where there is no `XDG_RUNTIME_DIR`, macOS among them; the directories are mode 0700 and the files 0600. The server removes them 12 hours after the paste, since an agent may read an image only when the message is sent, and the oldest earlier while all of them hold more than 256 MiB; a paste that was not completed is removed at once, or after a minute without its next chunk. A runtime directory that is not the user's own with mode 0700 is not used. The clipboard is read only when you press the key: with `wl-paste` in a Wayland session, `xclip` in an X11 one, and `osascript` on macOS, where PNG, JPEG, GIF and WebP images are pasted as they are and TIFF, HEIC, HEIF and BMP ones as PNG. A window with no clipboard to read, one reached over ssh say, says so. The action is `paste-file`. A server from before it answers that pasting files needs a newer server.

### `session list`, `pane list`, `pane focus`

`devtools session list --json` and `devtools pane list --json` print one object per line for each session or pane of the devtools server. `devtools pane focus --direction left|right|up|down` moves the focus to the neighbouring pane of the pane it runs in: exit 0 moved, 1 no pane that way, 2 an error; editors use it for navigation across panes.

### `server`

`devtools server` is the server; the service manager runs it. `devtools server status` says whether it runs (exit 0) or not (exit 1, with the command that starts it), how its last upgrade went, and whether another build is installed.

An update of devtools does not restart the server, so that it keeps the shells: the server upgrades itself live to the installed build (below), or `devtools server restart` does it at once. `devtools server status` says when the server itself saw another build installed:

```text
running, pid 4242, version 0.1.0+6ee3170, protocol 1
4 sessions, 9 panes, 2 windows
socket /Users/me/.local/state/devtools/server.sock
The server runs 0.1.0+6ee3170, but 0.1.0+04c5fef is installed.
Run devtools server restart to start the installed one.
```

After a live upgrade the server runs the installed build, so this is gone at once, and status says `upgraded from 0.1.0+6ee3170 2m0s ago, 9 programs kept` instead, or why the last upgrade failed. When only this devtools is another version than the server (a build of a worktree, say, or a server from before the watch, which says nothing), it says `The server runs 0.1.0+6ee3170, and this devtools is 0.1.0+04c5fef-dirty.` and no more: that is not a pending restart.

`--json` prints the same as one object: `pid`, `version` (the server's), `gen`, `boot`, `sessions`, `panes`, `clients`, `socket`, `upgraded` (the last live upgrade, absent when there was none), and `cli_version` (this devtools), `installed` (the build the server saw installed, `""` when none, `unknown` for one whose version does not tell it from the running one), `restart_pending` (true when the server saw another build installed) and `cli_differs` (true when this devtools is another version than the server).

The server notices an update itself: every 10 seconds it looks where the devtools it was started through (the one on the profile, a symlink that follows the active generation) points, and when that is another file than the one it runs it asks it for its version (a build that prints the running version, as two dirty builds of one commit do, is `unknown`). While an update waits for a restart, the status row of every devtools window shows `↑ update` in the right group, and `prefix ?` ends its hints with `↑ update installed, run devtools server restart`; the windows that reconnect after a live upgrade lose it. Another machine whose server waits for a restart is marked `↑` after its name in the status row, and in the hub its heading says `update installed, restart pending`; the hub also names the version of another machine's server when it is not the one this machine's server runs, `macmini   0.1.0+6ee3170` say. A server or a client from before this works with one from after it in both directions; it just does not say any of this.

`devtools server restart` upgrades the server to the devtools that is installed now, in place: the server hands its sessions, its panes and their terminals to the new build in the same process (same pid, so launchd and systemd notice nothing), and every program keeps running with its screen, its scrollback, its modes and the input it had not read yet. Windows lose their connection for about half a second and reconnect by themselves; a window shows "<machine> upgraded to <version>." Keys typed in that half second are dropped. The command prints both versions and waits for the outcome:

- the server already runs the installed build: it says so and does nothing (exit 0);
- the server is answering a search of its conversations for another machine (`devtools ai search --machines` there, at most 15 seconds): it says that it cannot upgrade now and to try again, and does nothing (exit 1), since the program of the search is not one the new build could end at its deadline; the automatic upgrade below tries again after its 10 minutes;
- the installed build cannot take the programs over (an older devtools without the live upgrade, another system, a protocol the open windows do not speak, a terminal format it cannot read): it says why, then asks and restarts the service as before (`--yes` does not ask);
- the exec of the new build fails, or the new build cannot take over and gives the process back to the old one: the server goes on with the old build and every program still runs (exit 1);
- neither build can take over: the server starts cold, as after a restart, and the programs start again (exit 1). This is never chosen while the old build can still take the programs back.

`devtools server restart --cold` is the restart of before: it ends every program, after asking when programs are running (`--yes` does not ask). A session survives it as its directory and layout; the programs in it start again. A pane brings back what it ran: Claude Code, Codex and `devtools ai` resume their conversation (`claude --resume`, `codex resume`, `devtools ai resume`; Codex on Linux only), and Neovim starts again, without the files it had open. It does so after a reboot or a crash too, and runs it from the pane's shell, so its startup files and direnv apply first; when it fails, or quits, the pane is that shell. Both restart the service only when the server that answered is the one the service manager runs.

What a live upgrade does not carry: the connections of the windows (they reconnect), a connection to the [ssh agent](#the-ssh-agent) of that moment (the socket is listened on again by the new build, and one made in the half second between is refused), the environment of the service (an environment change in `programs.devtools.server.environment` needs `--cold`), a bell or a clipboard write of the moment of the handover, and, on macOS, the last output of a program that ends in the fraction of a second the new build takes to start. The first upgrade from a build without the live upgrade restarts the programs. A libghostty update that changes its snapshot format cannot be taken over live; restart says so and offers `--cold`.

The server also upgrades itself, live, once the watch above sees a new devtools installed, so a `home-manager switch` is all an update needs: the build must be in the Nix store and stay the same file for 30 seconds, and the server waits for a moment in which no window had input for 3 seconds (at most an hour), at most once in 10 minutes, and never tries a build again whose last attempt failed. It upgrades to exactly the file the watch saw, and not at all when the profile moved on meanwhile. This is on by default; to turn it off, and upgrade only with `devtools server restart`, set it in the service's environment and restart the service once (`devtools server restart --cold`), since a live upgrade keeps the old environment:

```nix
programs.devtools.server.environment.DEVTOOLS_AUTO_UPGRADE = "0";
```

Every attempt is recorded in `upgrade.json` in the state directory, and `devtools server status` says how the last one went. What a broken build does:

- it does not start, or cannot read this server's terminals: the server asks it first (`server upgrade-check`), refuses it, keeps running with every program, and says so in `server status`; it does not try that build again;
- it takes over and then gives the process back (it cannot adopt the programs): the old build runs again in the same process with every program;
- it takes over and then crashes, in its first minute: the programs end with the process, and the service manager starts the profile's devtools again, that same build; the sessions come back as after `--cold` (their layout and directories, new shells). The attempt is recorded as crashed, and the automatic upgrade never takes that build again;
- it crashes at every start: the service manager restarts it for as long as it crashes (launchd every 10 seconds; systemd after 1 second, growing to 10, without a start limit), as a broken build does after `--cold`. The recovery is to switch the profile back (`home-manager switch --rollback`, or the previous generation): the manager's next start runs the old build, which records the attempt as crashed and does not take the broken build again.

A change to the service itself, the unit or the agent the home-manager module writes, reaches the server on its own too. On Linux the unit is never restarted by a switch (`X-SwitchMethod = keep-old`); the switch's daemon-reload hands the new restart and stop settings to the running unit. On macOS home-manager replaces a changed agent, which restarts the server and its programs, as `--cold` does. An environment change (`programs.devtools.server.environment`) needs that restart on Linux too: `devtools server restart --cold`.

### `pair`

`devtools pair <name>` pairs a phone, see [a phone](#a-phone). The name is of small letters, digits and `-`. It needs a terminal, since it asks you to compare three words, and a window large enough for the code; the text under it says the same.

```sh
devtools pair iphone
devtools pair iphone --address box.example --address 192.168.1.20 --port 2222
devtools pair list
devtools pair remove iphone
devtools pair remove --machines iphone
```

- `--address`, repeatable: where the phone reaches this machine, in the order to try. Without it these are the addresses of its interfaces, those of a private network such as Tailscale first.
- `--port`: the port of sshd, 22 without it.
- `--from`: patterns of sshd's `from=`, separated by commas; the key is accepted from there alone.
- `--program`: the devtools the phone starts, an absolute path outside the Nix store that stays the same after an update. Without it, it is the one on `PATH`.
- `--sshd-key`: the file of sshd's public ed25519 key, when it is not `/etc/ssh/ssh_host_ed25519_key.pub`. The key the phone will pin is the one sshd shows; a file that says another is refused.
- `--key`: pair by hand with the text the app shows, where [Nix declares the keys](#keys-that-nix-declares).

`pair list` prints the name, the day and the id of each. `pair remove` exits with status 4 when no phone has the name. A machine that did not confirm the removal to `--machines`, because it was not reached or its `devtools` is older than `pair`, is remembered: `pair list` names it, and `pair remove --machines` with the name or the id asks it again. `pair remove --forget <machine>` with the name or the id gives up on a machine that is gone for good. It removes nothing there: should the machine still run, the phone can still use it. `devtools phone` is the command behind the phone's key and is not for typing.

### `version`

Prints the version of this build: the Nix package's version and the commit it was built from, `0.1.0+04c5fef`, with `-dirty` when the tree had uncommitted changes. A `go build` in a checkout prints the commit alone, and a build without either `dev`. `devtools --version` prints the same.

```sh
devtools version
```

### `bookmark`

Manages named bookmarks for directories that do not follow the managed bare-worktree layout, like a dotfiles checkout or a notes directory. Bookmarks show up in `list`, `switch`, and `pick` alongside discovered worktrees, and their session is named after the bookmark.

`add` stores the given path, or the current directory when the path is omitted. Bookmarks are stored in the local config file.

```sh
devtools bookmark add dotfiles ~/.dotfiles
devtools bookmark add notes
devtools bookmark list
devtools bookmark remove notes
devtools switch dotfiles
```

### `ai`

Starts a conversation with Claude Code (the default) or Codex in the current directory, in a full-screen view; a prompt given is sent as the first message. `--harness codex` picks Codex, `--model` a model other than the harness's default. Both harnesses run with every permission (Claude Code with `bypassPermissions`, Codex with approval `never` and `danger-full-access`): a conversation can do anything you can. See [AI conversations](#ai-conversations). In a pane its images are drawn with kitty graphics while the windows that show the pane all draw [images in panes](#images-in-panes), and in half blocks otherwise; the view asks again every two seconds, so it follows windows that come and go.

```sh
devtools ai
devtools ai "why does the parser test fail?"
devtools ai --harness codex
devtools ai resume 0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b
devtools ai resume
```

Closing the terminal of a `devtools ai` outside a devtools pane leaves the conversation running headless, also while it is still starting, logging to `ai/log/<id>.log` (only to a regular file of yours: anything else in its place is left alone, and the output is dropped), until it has had nothing to do for 30 minutes (see [AI conversations](#ai-conversations)); nothing is printed to the terminal that is gone, and `devtools ai resume <id>` attaches to it again. `devtools ai host <id>`, hidden, runs a conversation that way from the start, with no view at all, resuming it, or starting it from its spawn description when it has none yet: it is what starts a spawned conversation.

Enter sends a message; `shift+enter` or `alt+enter` starts a new line, and the composer grows up to a third of the screen. Up on the first line of an empty composer brings back your last message of the conversation, and up again the ones before it; down walks forward again and, past the latest, back to the empty composer. A message of several lines brought back moves between its lines first, and editing one makes it a new draft; its images are not attached again. This is insert mode's: in normal mode `k` on the first line goes up into the transcript. A message shows in the transcript, or in the list of queued messages, as soon as you send it, its mark muted until the harness has taken it. One that could not be sent leaves it again and comes back into the composer with its images, or, when you have typed since, in front of what you typed, a blank line between them, and a notice says why. What the composer holds is kept for each conversation in `ai/drafts/<id>.json` under the state directory (mode 0600), written a second after it last changed and when the view closes, and removed once the composer is empty, after a send or a `ctrl+c`: the conversation opened again, by `devtools ai resume` or in place from the sidebar, shows it again, but a fork opens with the message it was cut before instead. A new conversation whose only text is its draft is still listed by the conversation picker. A message still waiting to be sent when the view closes, behind a switch of harness say, is not sent then: it goes into the draft, in front of what you typed. An image of a draft that is gone by then is left out. Two views of one conversation write their drafts over each other, and the one written last is the one kept. A message sent with enter while the agent works waits in the queue, held by the harness until the turn ends, and is sent then: the status bar counts the queued messages, and they are listed above the composer, each on one line and cut to fit, at most three rows with a count of the rest. `alt+e` takes the message queued last back into the composer, with its images, in front of what you typed, and `alt+x` drops it; one the harness has taken meanwhile is not taken back, which a notice says, and neither is a steered message, which the harness already has. `ctrl+s` sends the message into the running turn instead: Claude Code takes it in after the next tool call ends, or runs it as the next turn when no tool call follows, and Codex adds it to the turn (`turn/steer`). A steered message is listed as `steered` until the turn it went into has ended, and no longer once it runs as a turn of its own (a Claude Code steer that no tool call took in stays listed until claude starts it, even while the conversation is idle in between); with no turn running `ctrl+s` sends as enter does, and while a switch of harness waits it queues. Subagents and workflows that are running, in the turn or in the background after it, are listed above the composer, one line each with what they do now and how long they have run, and so are the spawned conversations that work or wait on a question ([see above](#spawned-conversations-in-the-view)); the status bar says `working` as long as one runs, even when the conversation's own turn has ended. `ctrl+g` gives that list the keys: up and down (or `j` `k`) choose, enter opens the agent's view, and `esc` goes back, from the agent's view to its row and from the list to the composer; a click on a row opens it at once. `x` pressed twice within two seconds, on a row or in the agent's view, stops that agent alone (its row says `stopping` meanwhile) and leaves the turn running: Claude Code stops the task (its `stop_task` request), and the agent's card says it was interrupted. Codex offers no way to stop one of its agent threads, so there a notice says it can't, as it does for an agent nested in another. `ctrl+c` interrupts the turn (the status bar says `interrupting` until it has ended), and a second `ctrl+c` within two seconds also drops the queued messages, those sent while a switch of harness waits for its turn among them. A harness that has not stopped 5 seconds after the interrupt is told of with a notice, `Claude Code did not stop; ctrl+c again to end it`: the next `ctrl+c` ends the harness's process, the turn stands as interrupted, and the harness starts again resuming its session (`Ended Claude Code; resumed the session` in the transcript), with the queued messages still queued (or dropped, when that `ctrl+c` was the second within two seconds). A turn from which the harness sends nothing for 5 minutes gets a notice, `No output from Claude Code for 5m; ctrl+c to interrupt`, and `no output for 5m` in the status bar, as does a request the harness has been trying again for 15 minutes (`retrying for 15m`); neither ends anything, and both go as soon as the harness sends again. A harness that exits by itself (a crash, not an interrupt nor the end of the conversation) is started again resuming its session, at most 3 times in 10 minutes, after which the conversation ends as before: the transcript says `Claude Code exited (code 2); resumed the session`, the turn it cut stands as ended, and the message of that turn is not sent again but put back into the composer, in front of what you typed, with the messages that were queued behind it, which the crash took with it; a headless conversation is started again the same way.
 `ctrl+o`, or a click on its header, opens and closes the last card (a command's output, a file's diff, a tool's arguments and result). `page up` and `page down` or the mouse wheel scroll. `/harness` switches harness, or opens the harness picker (up and down choose, enter switches, `esc` closes it); `/resume` opens the conversation picker. `/title <title>` renames the conversation, taking the first line of the title, cut to 80 characters as the title a first message gives is: the record, the conversation picker, the terminal's title and every other view attached to it follow, and a first message sent later no longer names it; `/title` alone shows the title. A conversation that runs in an older `devtools ai` cannot be renamed from a newer view, which says so.

`/model` opens a picker of the models of the harness that runs, as its probe lists them (the same listing as `/harness`), each with the efforts it takes: up and down choose a model, left and right its effort, and enter sets both for the next turns, as a click on a model or on one of its efforts does; `esc` closes it. The model and the effort in use are marked, also when another view changes them while the picker is open, and the status bar shows the new ones at once, and the old ones again should the harness refuse them. A model keeps the effort in use when it takes it; one whose listed efforts do not include it needs an effort chosen, and enter on it without one says so and leaves the picker open. `/model <model> [effort]` sets them without the picker; a model the harness did not list, an effort that model does not take, or no effort for a model that does not take the one in use, is refused with a notice (when the models could not be listed, the harness itself decides). A `/model` typed before the models are listed waits for the listing, and a message sent after it still reaches the harness after it. `/compact` asks the harness to compact its context: the status bar says `compacting` until it is done, and the transcript shows the compaction's divider. While a turn runs, Claude Code holds the `/compact` until the turn ends, like a queued message, and runs it after the messages queued before it, whose turns do not end the `compacting`; Codex compacts only between turns, so a `/compact` during one is refused with a notice.

Notices show in the top right corner, at most three, with a mark for their kind, and leave by themselves after eight seconds. A request to the model's API that failed and that the harness tries again by itself shows as one notice that counts the attempts (`attempt 2 of 10`), each new attempt replacing the one before. Errors, such as a turn that failed or a call the harness refused, stay until you click them; a click on any notice dismisses it.

A `/` typed into the empty composer opens the command palette above it: the view's own commands, `/harness`, `/model`, `/compact`, `/rewind`, `/fork`, `/title`, `/resume`, `/copy-ref`, `/keys` and `/q`, then the slash commands the harness offers, each with its arguments and what it does, as the harness reports them (Claude Code's list follows its changes, such as an MCP server adding its prompts; Codex has none, so only the view's are listed). What you type after the slash filters the list, its letters in order anywhere in a name, best matches first. Up and down (`tab` and `shift+tab` too) choose, and enter runs the command as if you had typed it, or, for one that needs an argument (shown as `<arg>`), puts it in the composer for you to finish; with no match enter sends the text as typed. `esc` closes the palette and keeps the text, and a space closes it too. An `@` at the start of a word completes a path: the harness lists the files and directories that match what follows the `@` (Claude Code's file suggestions, Codex's fuzzy file search, in the conversation's directory), shortly after you stop typing and without ever holding the screen or a message up. They show above the composer, long ones cut in the middle; up and down choose, `tab` or enter puts the path in, in quotes (`@"my notes/plan.md"`) when it holds a space, and a directory stays open for the completion to go on inside it (a quoted one with the cursor before its closing quote, so the text after it stays out of the path). The list only ever offers the paths of the word as it is now, and is left out on a screen too short to hold a row of it above the composer. `esc` closes the list for that word. A harness that cannot complete paths says so once. While the palette or the list is open it has the keys, except those that edit the text; a question card that comes meanwhile closes it and takes them. `ctrl+c` clears the composer, or closes the view when it is empty, as `ctrl+d` does; `ctrl+h` `ctrl+j` `ctrl+k` `ctrl+l` are left to the panes of the devtools window. The status bar shows the harness, the model and its effort, how full the context window is, the tokens, the cost (Claude Code only; Codex reports none), the queued messages, and the project and worktree, and the usage limit of your account when the harness reports one (Claude Code with a claude.ai login, Codex with a ChatGPT one): `usage 85%` from 80 percent of the limit on, and `limited until 14:30` while it is reached or a turn failed for it, until the reset or a turn that runs; when the reset comes, the status bar drops it and a notice says the limit has reset. A turn that fails says what to do when the harness tells why: log in again (`claude auth login`, `codex login`), wait for the usage limit or for an overloaded API, check the network, or `/compact` a conversation that no longer fits the context; other failures show the harness's own words, as its error does in the transcript. A harness that is not installed, or older than `devtools ai` supports, is named with what to do when a conversation starts, resumes or switches to it, instead of the error of the start; a harness that is not logged in is told by the first turn that fails for it.

Images go with a message as chips in the composer, shown as `[image name]`. Pasting nothing but the paths of image files (PNG, JPEG, GIF or WebP by their names, absolute and quoted for a shell where they need it, which is what `prefix ]` pastes from the window's clipboard) attaches them instead of inserting the paths; any other paste is text. `ctrl+v` reads the clipboard of the desktop: copied image files are attached by their paths, an image (a screenshot) is written to a file of its own, mode 0600, under `<state>/ai/images/` and attached, where it stays for twelve hours, and text is inserted as text. A chip moves and deletes as one character: backspace takes it whole. A message takes at most eight images: of more pasted or copied, the first eight are attached and the view says so. A paste whose files do not answer within a third of a second, on a network mount gone away say, is text. What `ctrl+v` reads after the message was sent or the composer cleared is dropped, never put into the next message. They go to the conversation by path, from a view attached over the socket too, and the host reads each file when the message is sent: a regular file, not a symlink or a pipe, of at most 20 MiB, whose first bytes must be those of a PNG, JPEG, GIF or WebP image; anything else refuses the whole message with a notice. Claude Code gets the image inline. Codex reads an image itself, perhaps only once the turn before has ended, so it gets the path of the host's copy of what was read when the message was sent, under `<state>/ai/images/` for twelve hours, and the transcript of a Codex conversation shows that copy. The messages queued behind a turn hold at most 256 MiB of images together; one past that is refused with a notice until the queue has moved on. Likewise at most 32 messages wait in the queue, with at most 16 MiB of text together. A host that runs since before images were added, headless say, takes no images: a view refuses to send them there and says so. The transcript keeps the paths of a message's images.

The transcript draws a message's images under its text, and the image a Codex agent looked at under its card, each at most a third of the screen tall and as wide as the message, scaled down to fit and never up. Outside devtools, in kitty 0.28 or later or Ghostty 1.0 or later reporting 24-bit colour, an image is drawn with kitty graphics: sent to the terminal once, shortly after the first frame that shows it (and again after the view was suspended), and freed when no message shows it any more and before the view quits. The view tells these terminals by their answers as it starts: to the kitty graphics query, which must come before the answer to DA1, and to XTVERSION, which must name one of them, since other terminals that take kitty images (WezTerm, Konsole, older kitty) do not draw the Unicode placeholders the view places images with. Inside a devtools pane the view asks only when the pane's server says, as `devtools ai` starts (a hello of at most a second), that it passes images on to its windows; the server then answers the query only while a window that draws images (see [`attach`](#attach)) shows the pane and no window that draws none does, and the pane answers XTVERSION with `devtools`, which counts there and nowhere else. So a pane shown only in such windows, reporting 24-bit colour (`COLORTERM=truecolor`), draws images with kitty graphics as kitty does, and a pane shown in any other terminal, also beside such a window, or of a server older than that, draws them as below. Since the windows of a pane come and go (a detach, the same pane opened again from another terminal, a second window on the session), the view in such a pane asks again every two seconds and draws its images anew when the answer changed: for at most about that long a window that came to show the pane shows blanks where the images go, or half blocks where it could draw them. Everywhere else an image is drawn in half blocks: two pixels a cell, in its own colours in a terminal of 24-bit colour and in the nearest of the 16 colours otherwise. A terminal without colour or a locale that is not UTF-8 shows the image's chip, `[image name]`, and so does an image the view cannot draw: a file it cannot read as a regular file (a symlink, a pipe, a file gone), one over 20 MiB, of more than about 25 million pixels or whose decoding would take more than 128 MiB (a PNG of 16 bits a channel or a progressive JPEG reaches that with fewer pixels), one that does not decode, and WebP, which the view does not decode. Reading and decoding happen beside the screen, never holding it up; the view keeps the pixels of at most 16 images and reads one again when it is drawn again.

When the view closes it prints the id; `devtools ai resume <id>` opens the conversation again, with its earlier messages, in a new view. When the conversation is still running, headless or in another terminal, the view attaches to it rather than starting it again: it shows the conversation as it is, a turn still running included, and takes messages, answers, interrupts and harness switches as any view does; closing it (`ctrl+c`, `ctrl+d`, or its terminal going away) leaves the conversation running and says so, and a conversation that ends while it is shown ends the view. Inside a devtools pane such a view counts as an agent of the kind `ai` like any other. An id that is not one is refused at once; a conversation open in another `devtools ai` that cannot be attached to (one whose socket path under the state directory would be too long) is reported after a wait of two seconds, as is one whose `devtools ai` is still stopping by then; one whose `devtools ai` has begun to take views by then is attached to. `devtools ai resume` without an id opens the conversation picker (see [AI conversations](#ai-conversations)) and resumes the conversation picked; `esc` leaves without starting anything. Needs a terminal; reaches no multiplexer.

```sh
devtools ai list [--scope worktree|project|directory|all] [--dir DIR] [--live] [--harness claude|codex] [--limit N] [--json]
devtools ai search <query> [the same flags]
devtools ai list --machines [--live] [--harness claude|codex] [--limit N] [--json]
devtools ai search <query> --machines [the same flags]
devtools ai read <ref> [--mode summary|transcript] [--from-turn N] [--max-bytes N] [--json]
devtools ai list --archived [the flags of list but --machines]
devtools ai archive <ref>...
devtools ai unarchive <ref>...
devtools ai cleanup [--days N] [--dry-run]
```

`devtools ai list` prints the conversations of the scope, newest first, as a table: the title, the harnesses, when it last changed, where it worked (the project and worktree, else the directory) and its ref. The scope is the current worktree, or outside a project the current directory; `--scope project`, `--scope directory` with `--dir` (the current directory without it; `--dir` alone means `--scope directory`) and `--scope all` widen or move it. `--live` keeps the conversations a `devtools ai` has open now, `--harness` those that ran on one harness, and `--limit` shows up to 50 (20 by default); when more match, it says so on standard error. `devtools ai search <query>` takes the same flags and keeps the conversations whose title or messages hold the query, ignoring case, with the text around the match under each row. `--dir` with another scope, a worktree or project scope outside a project, an unknown scope or harness, and a limit outside 1 to 50 are refused. `--machines` also lists the conversations of the machines of the config, in the scope `all` only, with a `machine` column before the ref (see [AI conversations](#ai-conversations)). Neither lists a conversation that never had a message, nor one of the archive; `--archived` lists the archive instead, of this machine only, so it is refused with `--machines`.

`devtools ai archive <ref>...` puts conversations into the archive, out of the history, and `devtools ai unarchive <ref>...` takes them out again; each ref is that of `read`, a `devtools ai` conversation must exist, and the command says how many changed. `devtools ai cleanup` removes the conversations of `devtools ai` that have not changed for the days of the config's `ai-cleanup` line, or of `--days`, as the cleanup of that line does (see [AI conversations](#ai-conversations)); without either it is refused.

`devtools ai read <ref>` prints one conversation: the ref is the id `devtools ai` prints, or the ref of the list, `devtools:<id>`. `--mode summary` (the default) gives each of your messages and the final answer of each turn, a message you sent while a turn ran counted in that turn; `--mode transcript` every message of the agent, with each tool it used on a line of its own (its name and main argument, never its output), in the order they came. At most `--max-bytes` of the conversation's text are read (32 KiB by default, 256 KiB at most), whole turns while they fit; the bound counts the text as the conversation holds it, so the names, the indentation and a control character replaced by `�` come on top. A cut read prints on standard error the command that goes on from there, with its `--from-turn` and the same mode, budget and `--json`; a single turn longer than the budget is cut to fit, and when it is the last turn, standard error says that only a larger `--max-bytes` gives more of it. A ref that is not one, or that names no conversation on this machine, is refused.

`ctrl+c` (SIGINT) or SIGTERM stops any of the three: it ends the `codex app-server` it started, waits for it to go, and exits with 130 or 143 without printing.

With `--json` each of the three prints one JSON document instead. `list` and `search` print `{"scope", "conversations": [{"ref", "harnesses", "title", "snippet", "cwd", "worktree", "updated", "parent", "live", "status", "machine"}], "more", "notices": [{"source", "kind", "detail"}]}`, `updated` in RFC 3339 UTC, `snippet`, `parent` and `status` only when they have a value; with `--machines` a notice of another machine's source also has its `machine`, a conversation of another machine has `"remote": true`, and the document has `"machines": [{"name", "searched", "reason", "detail", "remote"}]`, this machine first with `remote` false and then those of the config with `remote` true, `reason` (`login`, `unreachable`, `no-devtools`, `no-server`, `incompatible`, `auth`, `host-key`, `no-index`, `protocol`, `refused`, `timeout` or `cancelled`) and `detail` only for a machine skipped; `read` prints `{"ref", "title", "cwd", "machine", "segments": [{"harness", "session", "model"}], "turns": [{"turn", "role", "harness", "text", "tools": [{"name", "brief"}]}], "truncated", "next_turn", "untrusted": true}`, the `tools` of a message of the agent being those it used before its text (a last message without text holds those after). Fields may be added, none are renamed or removed. None of the three needs a terminal or reaches a multiplexer.

```sh
devtools ai mcp
```

`devtools ai mcp` is the MCP server of the devtools tools, started by Claude Code or Codex over standard input and output: `conversations_search`, `conversation_read`, `harnesses_list`, `conversation_spawn`, `conversation_status`, `conversation_wait`, `worktrees_list`, `worktree_diff`, `conversation_send` and `conversation_interrupt`, all read-only but `conversation_spawn`, `conversation_send` and `conversation_interrupt` (see [AI conversations](#ai-conversations) for how to add it). A `devtools ai` conversation starts it for its own harness with `DEVTOOLS_AI_CRED`, and its tools then run in that conversation. It reaches no multiplexer and ends with its input, or on SIGINT or SIGTERM.

## Configuration

devtools reads two config files with one grammar: `$DEVTOOLS_CONFIG`, falling back to `$XDG_CONFIG_HOME/devtools/config` and then `~/.config/devtools/config` (home-manager writes this one), and then the same path with `.local` appended, which `devtools bookmark` writes. The format is line-based; blank lines and lines starting with `#` are ignored, and an unknown directive or a malformed line is an error that names the file and the line:

```text
# workspace roots, searched in order; the first is the primary root
root ~/dev
root ~/work

# name followed by path; paths may contain spaces
bookmark dotfiles ~/.dotfiles
bookmark notes ~/Documents/notes

# the backend outside a multiplexer: devtools (the default), tmux or herdr
multiplexer devtools

# other machines, by ssh host alias; connect keeps the connection
machine macmini connect
machine macbook

# key bindings of the devtools window
bind prefix+f hub new
unbind prefix+q

# one of the colour tokens strong, muted, raised, selection, warning: light, dark
color selection #d0e0ff #304060

# the ssh agent of the window you worked in last, and this machine's own
ssh-agent ~/.ssh/agent.sock
ssh-agent-fallback ~/.1password/agent.sock

# limits on conversations that devtools ai conversations spawn: depth,
# live per conversation, live per machine, and optionally spawns per
# conversation a minute
ai-spawn 4 16 32

# remove the conversations of devtools ai unchanged for this many days
ai-cleanup 30

# the key for notifications to a phone: the .p8 file, its key id, the team id
phone-push ~/.config/devtools/AuthKey.p8 ABCDE12345 TEAM123456
```

`root` lines are used only when neither `--root` nor `DEVTOOLS_ROOT` is set. `ssh-agent` and `ssh-agent-fallback` are read by the server, see [the ssh agent](#the-ssh-agent). `ai-spawn` takes three whole numbers, the depth from 1 to 16 and the two others from 1 to 256, and replaces all three defaults, and an optional fourth, the spawns a conversation may make in a minute, from 1 to 600, which replaces the rate of 10, see [AI conversations](#ai-conversations); a later line, or one of the `.local` file, wins. With home-manager it is `programs.devtools.ai.spawn = { depth = 4; perConversation = 16; perMachine = 32; };`, with `perMinute = 2;` for the fourth. `ai-cleanup` takes a whole number of days from 0 to 36500: the conversations of `devtools ai` that have not changed for that long, and are neither running nor archived, are removed, once a day (see [AI conversations](#ai-conversations)); 0, or no line, removes none, and a later line, or one of the `.local` file, wins. With home-manager it is `programs.devtools.ai.cleanupDays = 30;`. `phone-push` names the key for [notifications](#notifications): a path, absolute or beginning with `~/`, that may contain spaces, and two ids of ten capital letters and digits; a later line, or one of the `.local` file, wins. With home-manager it is `programs.devtools.phone.push = { keyFile = "~/.config/devtools/AuthKey.p8"; keyId = "ABCDE12345"; teamId = "TEAM123456"; };`. `bookmark` lines are managed by `devtools bookmark add` and `devtools bookmark remove`, but can also be edited by hand. `multiplexer` is overridden by `DEVTOOLS_MULTIPLEXER` and is not read inside a multiplexer. A line a backend has no use for (`machine` on tmux, `bind` on herdr) is read and ignored, so one config serves every backend.

## Development

Enter the Nix dev shell:

```sh
nix develop
```

Run tests:

```sh
go test ./...
```

Run the formatter for the Nix files:

```sh
nix fmt
```

Build the Nix package:

```sh
nix build
```
