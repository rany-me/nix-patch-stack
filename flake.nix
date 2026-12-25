{
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

    treefmt-nix = {
      url = "github:numtide/treefmt-nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    {
      self,
      nixpkgs,
      treefmt-nix,
    }:
    let
      inherit (nixpkgs) lib;
      systems = [
        "aarch64-darwin"
        "aarch64-linux"
        "x86_64-linux"
      ];
      forSystems = f: lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
      treefmtFor = forSystems (
        pkgs:
        treefmt-nix.lib.evalModule pkgs {
          projectRootFile = "flake.nix";
          programs.gofmt.enable = true;
          programs.deadnix.enable = true;
          programs.deadnix.priority = 1;
          programs.statix.enable = true;
          programs.statix.priority = 2;
          programs.nixfmt.enable = true;
          programs.nixfmt.priority = 3;
        }
      );
    in
    {
      overlays.default = final: _: { nix-patch-stack = final.callPackage ./package.nix { }; };

      packages = forSystems (pkgs: rec {
        nix-patch-stack = pkgs.callPackage ./package.nix { };
        default = nix-patch-stack;
      });

      devShells = forSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go
            pkgs.gopls
            pkgs.nil
            pkgs.quilt
            treefmtFor.${pkgs.stdenv.hostPlatform.system}.config.build.wrapper
          ];
        };
      });

      formatter = forSystems (pkgs: treefmtFor.${pkgs.stdenv.hostPlatform.system}.config.build.wrapper);
      checks = forSystems (pkgs: {
        formatting = treefmtFor.${pkgs.stdenv.hostPlatform.system}.config.build.check self;
        build = self.packages.${pkgs.stdenv.hostPlatform.system}.nix-patch-stack;
      });
    };
}
