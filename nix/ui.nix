{ buildNpmPackage }:

buildNpmPackage {
  pname = "caesium-ui";
  version = "0-unstable";
  src = ../ui;
  npmDepsHash = "sha256-XZOBoiAMlmifth4Pjc2YJphMqb/bnMB9CSqse9CSwJo=";
  npmBuildScript = "build:ci";
  installPhase = ''
    runHook preInstall
    test -s dist/index.html
    cp -r dist "$out"
    runHook postInstall
  '';
}
