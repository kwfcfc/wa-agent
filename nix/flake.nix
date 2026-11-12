{
  description = "waagent: WhatsApp Agent Platform bridge in Go";
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
    flake-utils.url = "github:numtide/flake-utils";
    # Agent CLIs (dsh, claude-code, pi, ...).  Its nixpkgs is deliberately not
    # made to follow ours: the packages are prebuilt on cache.numtide.com
    # against llm-agents' own pin, and following would rebuild dsh (a large
    # Node application) from source.
    llm-agents.url = "github:numtide/llm-agents.nix";
  };

  outputs = { nixpkgs, flake-utils, llm-agents, ... }:
    with flake-utils.lib; eachSystem ["x86_64-linux" "aarch64-linux" "aarch64-darwin"] (system:
      let
        pkgs = import nixpkgs { inherit system; };
        agents = llm-agents.packages.${system};
      in {
        devShells.default = pkgs.mkShellNoCC {
          packages = [
            # go.mod asks for 1.22; any newer toolchain builds it.
            pkgs.go
            pkgs.gopls
            # DeepSeek Harness.  `dsh --profile acp` is the ACP agent behind
            # AGENT_CMD (llm/acp); it reads DEEPSEEK_API_KEY.
            agents.dsh
            # npm for dsh/package-lock.json, which pins dsh in Dockerfile.agent
            # (keep its version equal to agents.dsh above).
            pkgs.nodejs_24
            # Renders .crow/*.jsonnet; lint them with crow-cli 7.0
            # (docker run codefloe.com/crowci/crow-cli:v7.0 lint --strict .crow/).
            pkgs.go-jsonnet
          ];
        };
      });
}
