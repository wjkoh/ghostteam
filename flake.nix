{
  description = "GhostTeam: Single-binary 24/7 internal AI agent workforce paired with GhostBook";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs = {
    self,
    nixpkgs,
  }: let
    supportedSystems = ["x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin"];
    forEachSupportedSystem = f:
      nixpkgs.lib.genAttrs supportedSystems (system:
        f {
          pkgs = import nixpkgs {inherit system;};
          inherit system;
        });
    version = "0.1.0";
  in {
    devShells = forEachSupportedSystem ({pkgs, ...}: {
      default = pkgs.mkShell {
        packages = with pkgs; [
          go
          go-tools
          go-task
          git
          sqlite
        ];
      };
    });

    packages = forEachSupportedSystem ({pkgs, ...}: let
      ghostteam = pkgs.buildGoModule {
        pname = "ghostteam";
        inherit version;
        src = ./.;
        vendorHash = "sha256-QOxvQlgF8MSLksQ5eZ9GU+zGhEJH5zIst7ksOB7JxD0=";

        env = {
          CGO_ENABLED = "0";
        };

        subPackages = ["cmd/ghostteam"];

        ldflags = [
          "-s"
          "-w"
          "-X main.BuildVersion=v${version}"
        ];

        meta = {
          description = "Single-binary internal AI agent workforce paired with GhostBook";
          homepage = "https://github.com/wjkoh/ghostteam";
          mainProgram = "ghostteam";
          platforms = supportedSystems;
        };
      };
    in {
      default = ghostteam;
      inherit ghostteam;
    });
  };
}
