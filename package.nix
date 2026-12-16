{
  lib,
  buildGoModule,
  makeWrapper,
  quilt,
}:

buildGoModule {
  pname = "overlay";
  version = "unstable";
  src = lib.fileset.toSource {
    root = ./.;
    fileset = lib.fileset.unions [
      ./go.mod
      ./go.sum
      (lib.fileset.fileFilter (file: file.hasExt "go") ./.)
    ];
  };
  vendorHash = "sha256-5xyEKZG1fogU7M2y+W6UH5pztscu77ZwIyLdGwMjrdU=";
  env.CGO_ENABLED = 0;
  ldflags = [
    "-s"
    "-w"
  ];
  nativeBuildInputs = [ makeWrapper ];
  # Nix is left to PATH: sources are fetched with the caller's pinned one.
  postInstall = ''
    wrapProgram $out/bin/overlay --prefix PATH : ${lib.makeBinPath [ quilt ]}
  '';
  meta = {
    description = "Quilt patch stacks for the packages of a flake's Nixpkgs overlay";
    mainProgram = "overlay";
    platforms = lib.platforms.unix;
  };
}
