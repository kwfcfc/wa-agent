{
  description = "waagent: WhatsApp Agent Platform bridge in Go";
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
    flake-utils.url = "github:numtide/flake-utils";
    # Agent CLIs. Not following our nixpkgs keeps cache.numtide.com's builds.
    llm-agents.url = "github:numtide/llm-agents.nix";
  };

  outputs = { nixpkgs, flake-utils, llm-agents, ... }:
    with flake-utils.lib;
    eachSystem [ "x86_64-linux" "aarch64-linux" "aarch64-darwin" ] (system:
      let
        pkgs = import nixpkgs { inherit system; };
        agents = llm-agents.packages.${system};
      in {
        devShells.default = pkgs.mkShellNoCC {
          packages = [
            pkgs.go
            pkgs.gopls
            pkgs.golines # golines -m 80 -t 4 -w <files>
            agents.dsh # the ACP agent; reads DEEPSEEK_API_KEY
            pkgs.nodejs_24 # npm for dsh/package-lock.json (same dsh version)
            pkgs.go-jsonnet # renders .crow/*.jsonnet
          ];
        };
      });
}
