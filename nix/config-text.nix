# The text of ~/.config/devtools/config (8.4.2 of the plan) from the values
# of the options of programs.devtools (8.4.1). A pure function: no pkgs, no
# lib, so the checks of nix/tests can call it without home-manager.
#
# Lines are written in this order, attribute sets sorted by name (the order
# of builtins.attrNames): `multiplexer` (when set), `root` (in list order),
# `machine`, `bind` and `unbind`, `color`, `ssh-agent` and
# `ssh-agent-fallback` (each when set), `ai-spawn` (when set, an attribute
# set of depth, perConversation and perMachine, integers, and perMinute, an
# integer written as a fourth number, or null or absent for none),
# `ai-cleanup` (when set, an integer of days), `phone-push` (when set, an
# attribute set of keyFile, keyId and teamId). Every line ends with a newline;
# no option set gives the empty text. The grammar is the one of
# internal/config (4.6); the values are checked by the module's assertions
# (nix/home-module.nix), not here.
{ roots ? [ ]
, machines ? { }
, bindings ? { }
, colors ? { }
, multiplexer ? null
, sshAgent ? null
, sshAgentFallback ? null
, aiSpawn ? null
, aiCleanupDays ? null
, phonePush ? null
}:
let
  sortedLines = set: f: map (name: f name set.${name}) (builtins.attrNames set);

  multiplexerLines = if multiplexer == null then [ ] else [ "multiplexer ${multiplexer}" ];

  rootLines = map (root: "root ${root}") roots;

  machineLines = sortedLines machines (
    name: machine: "machine ${name}" + (if machine.connect or false then " connect" else "")
  );

  # A binding of null removes a default binding; a string is the action and
  # its argument, as the `bind` line takes them.
  bindingLines = sortedLines bindings (
    chord: action: if action == null then "unbind ${chord}" else "bind ${chord} ${action}"
  );

  colorLines = sortedLines colors (token: value: "color ${token} ${value.light} ${value.dark}");

  sshAgentLines =
    (if sshAgent == null then [ ] else [ "ssh-agent ${sshAgent}" ])
    ++ (if sshAgentFallback == null then [ ] else [ "ssh-agent-fallback ${sshAgentFallback}" ]);

  aiSpawnLines =
    if aiSpawn == null then
      [ ]
    else
      [
        (
          "ai-spawn ${toString aiSpawn.depth} ${toString aiSpawn.perConversation} ${toString aiSpawn.perMachine}"
          + (if (aiSpawn.perMinute or null) == null then "" else " ${toString aiSpawn.perMinute}")
        )
      ];

  aiCleanupLines = if aiCleanupDays == null then [ ] else [ "ai-cleanup ${toString aiCleanupDays}" ];

  phonePushLines =
    if phonePush == null then [ ] else [ "phone-push ${phonePush.keyFile} ${phonePush.keyId} ${phonePush.teamId}" ];

  lines =
    multiplexerLines
    ++ rootLines
    ++ machineLines
    ++ bindingLines
    ++ colorLines
    ++ sshAgentLines
    ++ aiSpawnLines
    ++ aiCleanupLines
    ++ phonePushLines;
in
builtins.concatStringsSep "" (map (line: line + "\n") lines)
