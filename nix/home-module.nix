# The home-manager module of devtools (8.4 of the plan). It lives in the
# devtools flake, so the generated config and the binary that parses it are
# always the same revision. flake.nix: homeModules.default = import
# ./nix/home-module.nix self;
self:
{ config
, lib
, pkgs
, ...
}:
let
  inherit (lib) mkOption types;

  cfg = config.programs.devtools;

  # The five colour tokens of 4.6 and 5a.7.1.
  colorTokens = [
    "strong"
    "muted"
    "raised"
    "selection"
    "warning"
  ];

  # The three backend names of 5.3.10, copied as text: Nix cannot read a Go
  # constant.
  backends = [
    "devtools"
    "tmux"
    "herdr"
  ];

  # session.ValidMachine (internal/session).
  validMachine = name: builtins.match "[A-Za-z0-9][A-Za-z0-9._-]{0,63}" name != null;
  validColor = value: builtins.match "#[0-9A-Fa-f]{6}" value != null;
  # A name of server.environment ends up in DEVTOOLS_PASS_ENV, a list
  # joined with commas, so it must be a plain variable name.
  validVariable = name: builtins.match "[A-Za-z_][A-Za-z0-9_]*" name != null;
  # A key id and a team id of Apple's.
  validAppleId = id: builtins.match "[A-Z0-9]{10}" id != null;
  hasNewline = s: lib.hasInfix "\n" s;
  hasWhiteSpace = s: builtins.match ".*[[:space:]].*" s != null;

  bindingWords = lib.concatLists (
    lib.mapAttrsToList (chord: action: [ chord ] ++ lib.optional (action != null) action) cfg.bindings
  );

  service = import ./service.nix {
    program = "${config.home.profileDirectory}/bin/devtools";
    environment = cfg.server.environment;
    homeDirectory = config.home.homeDirectory;
    profileDirectory = config.home.profileDirectory;
  };
in
{
  options.programs.devtools = {
    enable = lib.mkEnableOption "devtools, the terminal multiplexer and project switcher";

    package = mkOption {
      type = types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      defaultText = lib.literalExpression "devtools.packages.\${pkgs.stdenv.hostPlatform.system}.default";
      description = "The devtools package. The default is the package of the flake this module comes from.";
    };

    roots = mkOption {
      type = types.listOf types.str;
      default = [ ];
      example = [ "~/dev" ];
      description = "Directories scanned for projects, one `root` line each. Empty: devtools uses ~/dev.";
    };

    machines = mkOption {
      type = types.attrsOf (
        types.submodule {
          options.connect = mkOption {
            type = types.bool;
            default = false;
            description = "Keep a connection to this machine for as long as the client runs.";
          };
        }
      );
      default = { };
      example = lib.literalExpression ''{ macmini.connect = true; macbook = { }; }'';
      description = "Other machines, by ssh host alias, one `machine` line each.";
    };

    bindings = mkOption {
      type = types.attrsOf (types.nullOr types.str);
      default = { };
      example = {
        "prefix+f" = "hub new";
        "prefix+q" = null;
      };
      description = "Key bindings by chord: a string is the action and its argument (`bind`), null removes the default binding (`unbind`).";
    };

    colors = mkOption {
      type = types.attrsOf (
        types.submodule {
          options = {
            light = mkOption {
              type = types.str;
              description = "The colour on a light background, #rrggbb.";
            };
            dark = mkOption {
              type = types.str;
              description = "The colour on a dark background, #rrggbb.";
            };
          };
        }
      );
      default = { };
      description = "Colour tokens (${lib.concatStringsSep ", " colorTokens}), one `color` line each.";
    };

    server = {
      enable = lib.mkEnableOption "the devtools server as a user service (systemd on Linux, launchd on macOS)";

      environment = mkOption {
        type = types.attrsOf types.str;
        default = { };
        example = {
          LANG = "en_US.UTF-8";
        };
        description = ''
          Variables of the server's environment. The server passes exactly
          these into every pane, besides its fixed allow-list, through
          DEVTOOLS_PASS_ENV, which the module adds. No store paths here: the
          unit text must not change on updates.
        '';
      };
    };

    sshAgent = {
      enable = lib.mkEnableOption ''
        the ssh agent of the devtools server: a socket that hands every
        connection to the ssh agent of the window you worked in last, the
        agent its ssh login forwards for a window of another machine, so the
        programs of the panes sign with the keys of the machine in front of
        you. It becomes the panes' SSH_AUTH_SOCK. Written as the lines
        `ssh-agent` and `ssh-agent-fallback`; the server reads them when it
        starts, a live upgrade included
      '';
      socket = mkOption {
        type = types.str;
        default = "${config.xdg.stateHome}/devtools/agent.sock";
        defaultText = lib.literalExpression ''"''${config.xdg.stateHome}/devtools/agent.sock"'';
        example = "/home/me/.ssh/agent.sock";
        description = "The socket the server hands the agent out on, an absolute path.";
      };
      fallback = mkOption {
        type = types.nullOr types.str;
        default = null;
        example = "/home/me/.1password/agent.sock";
        description = ''
          The agent of this machine: for a window of this machine that has no
          agent of its own (or has the socket above as its SSH_AUTH_SOCK), and
          when no window's agent answers. null: none.
        '';
      };
    };

    ai.cleanupDays = mkOption {
      type = types.nullOr (types.ints.between 0 36500);
      default = null;
      example = 30;
      description = ''
        After how many days without a change a conversation of devtools ai
        is removed, written as the line `ai-cleanup <days>`: its record, its
        messages and its logs under the state directory, unless it is running
        or archived. The sessions Claude Code and Codex keep themselves are
        never removed. null writes no line, and 0 the line `ai-cleanup 0`:
        both keep every conversation.
      '';
    };

    ai.spawn = mkOption {
      type = types.nullOr (
        types.submodule {
          options = {
            depth = mkOption {
              type = types.ints.between 1 16;
              description = "How deep a chain of spawned conversations may go; a conversation you started has depth 0.";
            };
            perConversation = mkOption {
              type = types.ints.between 1 256;
              description = "How many spawned conversations one conversation may have live at once.";
            };
            perMachine = mkOption {
              type = types.ints.between 1 256;
              description = "How many spawned conversations may be live on the machine at once.";
            };
            perMinute = mkOption {
              type = types.nullOr (types.ints.between 1 600);
              default = null;
              description = "How many conversations one conversation may spawn within a minute; null keeps the default of 10.";
            };
          };
        }
      );
      default = null;
      example = {
        depth = 4;
        perConversation = 16;
        perMachine = 32;
      };
      description = ''
        The limits on conversations of devtools ai that other conversations
        start, written as the line `ai-spawn <depth> <per-conversation>
        <per-machine> [<per-minute>]`. null writes no line and devtools'
        defaults hold: depth 4, 16 per conversation, per machine one per
        GiB of physical memory, at most 32, and 10 spawns a minute per
        conversation. A line replaces the defaults it names, the one per
        GiB included; without perMinute the rate stays at 10.
      '';
    };

    phone.push = mkOption {
      type = types.nullOr (
        types.submodule {
          options = {
            keyFile = mkOption {
              type = types.str;
              example = "~/.config/devtools/AuthKey.p8";
              description = ''
                The .p8 file of Apple's push service on this machine: absolute
                or beginning with ~/, readable by you alone. A string, never a
                path literal, which would copy the key into the Nix store,
                where everybody may read it.
              '';
            };
            keyId = mkOption {
              type = types.str;
              example = "ABCDE12345";
              description = "The id of that key, ten capital letters and digits.";
            };
            teamId = mkOption {
              type = types.str;
              example = "TEAM123456";
              description = "The id of the Apple developer team the key and the app belong to.";
            };
          };
        }
      );
      default = null;
      description = ''
        The key with which this machine sends notifications to the paired
        phones (devtools pair), written as the line `phone-push <path> <key
        id> <team id>`. null writes no line: nothing is sent.
      '';
    };

    multiplexer = mkOption {
      type = types.nullOr (types.enum backends);
      default = null;
      description = ''
        The default backend of this machine, written as the line
        `multiplexer <name>`. null writes no line and devtools' own default
        decides. DEVTOOLS_MULTIPLEXER overrides it per command; inside a
        multiplexer the line is not read. The module does not check that the
        named backend is installed, nor that server.enable is set for
        devtools: devtools answers a wrong combination at run time.
      '';
    };
  };

  config = lib.mkIf cfg.enable (
    lib.mkMerge [
      {
        assertions = [
          {
            assertion = lib.all validMachine (builtins.attrNames cfg.machines);
            message = "programs.devtools.machines: every name must be an ssh host alias of letters, digits, '.', '_' and '-', starting with a letter or a digit, at most 64 characters; got ${
              lib.concatStringsSep ", " (lib.filter (n: !validMachine n) (builtins.attrNames cfg.machines))
            }";
          }
          {
            assertion = lib.all (token: lib.elem token colorTokens) (builtins.attrNames cfg.colors);
            message = "programs.devtools.colors: every key must be one of ${lib.concatStringsSep ", " colorTokens}; got ${
              lib.concatStringsSep ", " (lib.filter (t: !lib.elem t colorTokens) (builtins.attrNames cfg.colors))
            }";
          }
          {
            assertion = lib.all (c: validColor c.light && validColor c.dark) (builtins.attrValues cfg.colors);
            message = "programs.devtools.colors: every light and dark value must be of the form #rrggbb";
          }
          {
            # One value, one line: a newline would write a second directive.
            assertion = !(lib.any hasNewline (cfg.roots ++ bindingWords));
            message = "programs.devtools: roots and bindings must not contain a newline";
          }
          {
            assertion =
              !cfg.sshAgent.enable
              || (
                lib.hasPrefix "/" cfg.sshAgent.socket
                && !(lib.any hasNewline ([ cfg.sshAgent.socket ] ++ lib.optional (cfg.sshAgent.fallback != null) cfg.sshAgent.fallback))
              );
            message = "programs.devtools.sshAgent: socket must be an absolute path, and neither it nor fallback may contain a newline";
          }
          {
            assertion =
              cfg.phone.push == null
              || (
                (lib.hasPrefix "/" cfg.phone.push.keyFile || lib.hasPrefix "~/" cfg.phone.push.keyFile)
                && !(lib.hasPrefix builtins.storeDir cfg.phone.push.keyFile)
                && !(hasNewline cfg.phone.push.keyFile)
              );
            message = "programs.devtools.phone.push: keyFile must be an absolute path or begin with ~/, without a newline and outside the Nix store, where everybody could read the key";
          }
          {
            assertion = cfg.phone.push == null || (validAppleId cfg.phone.push.keyId && validAppleId cfg.phone.push.teamId);
            message = "programs.devtools.phone.push: keyId and teamId are ten capital letters and digits each";
          }
          {
            assertion = lib.all validVariable (builtins.attrNames cfg.server.environment);
            message = "programs.devtools.server.environment: every name must be a variable name of letters, digits and '_'";
          }
          {
            assertion = !(cfg.server.environment ? DEVTOOLS_PASS_ENV);
            message = "programs.devtools.server.environment: DEVTOOLS_PASS_ENV is set by the module from the names of server.environment";
          }
          {
            # systemd splits an unquoted Environment= value at white space,
            # and home-manager writes the entries verbatim.
            assertion =
              !pkgs.stdenv.hostPlatform.isLinux
              || !(lib.any (v: hasWhiteSpace v) (builtins.attrValues cfg.server.environment));
            message = "programs.devtools.server.environment: on Linux a value must not contain white space (systemd would split it)";
          }
        ];

        home.packages = [ cfg.package ];

        # A symlink into the store, therefore read-only; devtools writes
        # ~/.config/devtools/config.local (4.6).
        xdg.configFile."devtools/config".text = import ./config-text.nix {
          inherit (cfg)
            roots
            machines
            bindings
            colors
            multiplexer
            ;
          sshAgent = if cfg.sshAgent.enable then cfg.sshAgent.socket else null;
          sshAgentFallback = if cfg.sshAgent.enable then cfg.sshAgent.fallback else null;
          aiSpawn = cfg.ai.spawn;
          aiCleanupDays = cfg.ai.cleanupDays;
          phonePush = cfg.phone.push;
        };
      }

      # The panes take their keys from the server's agent; a default, so a
      # value set by hand wins.
      (lib.mkIf cfg.sshAgent.enable {
        programs.devtools.server.environment.SSH_AUTH_SOCK = lib.mkDefault cfg.sshAgent.socket;
      })

      (lib.mkIf (cfg.server.enable && pkgs.stdenv.hostPlatform.isLinux) {
        systemd.user.services.devtools-server = service.systemd;
      })

      (lib.mkIf (cfg.server.enable && pkgs.stdenv.hostPlatform.isDarwin) {
        launchd.agents.devtools-server = {
          enable = true;
          config = service.launchd;
        };
      })
    ]
  );
}
