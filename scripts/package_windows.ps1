param(
    [string]$Version = "0.2.0",
    [ValidateSet("amd64", "arm64")]
    [string]$Arch = "amd64",
    [string]$OutDir = "dist",
    [string]$Publisher = "CN=WebCasa",
    [string]$GoBin = "go",
    [ValidateSet("thin", "bundled")]
    [string]$BundleMode = "thin",
    [string]$LocalLLMDir = "",
    [switch]$RequireMsix,
    [switch]$RequireSignature
)

$ErrorActionPreference = "Stop"

$RootDir = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
Set-Location $RootDir

if ($Version -notmatch '^\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$') {
    throw "Invalid Version '$Version' (expected semver X.Y.Z[-prerelease])"
}
$BaseVer = ($Version -split "-")[0]
$Parts = $BaseVer.Split(".")
foreach ($p in $Parts) {
    $n = [int]$p
    if ($n -lt 0 -or $n -gt 65535) {
        throw "Version segment '$p' out of MSIX uint16 range (0..65535)"
    }
}
$MsixVersion = "$($Parts[0]).$($Parts[1]).$($Parts[2]).0"

$env:GOTOOLCHAIN = "local"
if ($env:GOFLAGS -and $env:GOFLAGS.Contains("qa_visible_for_blackbox")) {
    throw "FAIL: qa_visible_for_blackbox build tag is forbidden in release packages"
}
$MsixArch = if ($Arch -eq "arm64") { "arm64" } else { "x64" }

New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
$OutAbs = (Resolve-Path $OutDir).Path

function Resolve-SdkToolPath([string]$ToolName) {
    $cmd = Get-Command $ToolName -ErrorAction SilentlyContinue
    if ($cmd -and -not [string]::IsNullOrWhiteSpace($cmd.Source)) {
        return $cmd.Source
    }
    $candidates = Get-ChildItem "C:\Program Files (x86)\Windows Kits\10\bin\*\x64\$ToolName" -ErrorAction SilentlyContinue | Sort-Object FullName -Descending
    if ($candidates -and $candidates.Count -gt 0) {
        return $candidates[0].FullName
    }
    return $null
}

$FlavorSuffix = if ($BundleMode -eq "bundled") { "-bundled" } else { "" }
$WorkDir = Join-Path ([System.IO.Path]::GetTempPath()) ("dv-pkg-" + [System.Guid]::NewGuid().ToString("N"))
$StageName = "DiveMakeup-$Version-windows-$Arch$FlavorSuffix"
$StageDir = Join-Path $WorkDir $StageName
$AssetsDir = Join-Path $StageDir "Assets"
New-Item -ItemType Directory -Force -Path $AssetsDir | Out-Null

$ImportedCertThumbprint = $null

try {
    Write-Host "=== Packaging Dive Makeup $Version ($BundleMode, MSIX=$MsixVersion) for windows/$Arch (CGO_ENABLED=0) ==="

    if (-not (Test-Path "packaging/assets/StoreLogo.png") -or -not (Test-Path "packaging/assets/AppIcon.ico") -or -not (Test-Path "cmd/dive/rsrc_windows_$Arch.syso") -or -not (Test-Path "cmd/dive-launcher/rsrc_windows_$Arch.syso") -or -not (Test-Path "cmd/dive-approval/rsrc_windows_$Arch.syso")) {
        & $GoBin run ./scripts/gen_icons.go
        if ($LASTEXITCODE -ne 0) { throw "gen_icons failed" }
    }

    foreach ($asset in @("StoreLogo.png", "Square44x44Logo.png", "Square150x150Logo.png", "Wide310x150Logo.png", "AppIcon.ico")) {
        Copy-Item (Join-Path "packaging/assets" $asset) (Join-Path $AssetsDir $asset) -Force
    }

    if ($BundleMode -eq "bundled") {
        if ([string]::IsNullOrWhiteSpace($LocalLLMDir) -or -not (Test-Path $LocalLLMDir)) {
            throw "BundleMode=bundled requires -LocalLLMDir containing bin/llama-server.exe and models/*.gguf"
        }
        $rtExe = Join-Path $LocalLLMDir "bin/llama-server.exe"
        $ggufs = Get-ChildItem (Join-Path $LocalLLMDir "models") -Filter "*.gguf" -ErrorAction SilentlyContinue
        if (-not (Test-Path $rtExe) -or -not $ggufs -or $ggufs.Count -eq 0) {
            throw "LocalLLMDir ($LocalLLMDir) must contain bin/llama-server.exe and models/*.gguf"
        }
        Write-Host "  -> Staging bundled local LLM runtime & preloaded models into local-llm/"
        $DestLLM = Join-Path $StageDir "local-llm"
        New-Item -ItemType Directory -Force -Path (Join-Path $DestLLM "bin") | Out-Null
        New-Item -ItemType Directory -Force -Path (Join-Path $DestLLM "models") | Out-Null
        Copy-Item (Join-Path $LocalLLMDir "bin/*") (Join-Path $DestLLM "bin") -Recurse -Force
        Copy-Item (Join-Path $LocalLLMDir "models/*") (Join-Path $DestLLM "models") -Recurse -Force
        if (Test-Path (Join-Path $LocalLLMDir "licenses")) {
            New-Item -ItemType Directory -Force -Path (Join-Path $DestLLM "licenses") | Out-Null
            Copy-Item (Join-Path $LocalLLMDir "licenses/*") (Join-Path $DestLLM "licenses") -Recurse -Force
        }
        Set-Content -Path (Join-Path $DestLLM "local-llm-manifest.json") -Value "{`"flavor`":`"bundled`",`"version`":`"$Version`",`"os`":`"windows`",`"arch`":`"$Arch`"}" -Encoding Ascii
    }

    $HasSignCert = (-not [string]::IsNullOrWhiteSpace($env:WINDOWS_SIGN_PFX)) -and (Test-Path $env:WINDOWS_SIGN_PFX)
    if ($RequireSignature -and -not $HasSignCert) {
        throw "-RequireSignature specified but WINDOWS_SIGN_PFX is missing"
    }

    $SignToolPath = $null
    if ($HasSignCert) {
        $SignToolPath = Resolve-SdkToolPath "signtool.exe"
        if (-not $SignToolPath) {
            throw "WINDOWS_SIGN_PFX provided but signtool.exe not found"
        }
        # Import PFX into CurrentUser\My temporarily so SignTool signs by SHA-1 thumbprint (zero password in argv!)
        # AND extract cert Subject to enforce AppxManifest Publisher consistency (Codex 7.2 & 7.3 P1).
        $securePass = ConvertTo-SecureString $env:WINDOWS_SIGN_PASSWORD -AsPlainText -Force
        $cert = Import-PfxCertificate -FilePath $env:WINDOWS_SIGN_PFX -CertStoreLocation "Cert:\CurrentUser\My" -Password $securePass
        $ImportedCertThumbprint = $cert.Thumbprint
        if ($Publisher -eq "CN=WebCasa" -and -not [string]::IsNullOrWhiteSpace($cert.Subject)) {
            $Publisher = $cert.Subject
        } elseif ($cert.Subject -ne $Publisher) {
            throw "MSIX Publisher '$Publisher' does not match signing certificate Subject '$($cert.Subject)'"
        }
    }

    # Update AppxManifest.xml via XML DOM (safe against special characters in certificate Subject; Codex 7.3 P1).
    [xml]$ManifestXml = Get-Content -Raw "packaging/windows/AppxManifest.xml.tmpl"
    $nsMgr = New-Object System.Xml.XmlNamespaceManager($ManifestXml.NameTable)
    $nsMgr.AddNamespace("m", "http://schemas.microsoft.com/appx/manifest/foundation/windows10")
    $identNode = $ManifestXml.SelectSingleNode("/m:Package/m:Identity", $nsMgr)
    if (-not $identNode) { throw "AppxManifest missing Identity node" }
    $identNode.SetAttribute("Publisher", $Publisher)
    $identNode.SetAttribute("Version", $MsixVersion)
    $identNode.SetAttribute("ProcessorArchitecture", $MsixArch)
    $ManifestPath = Join-Path $StageDir "AppxManifest.xml"
    $ManifestXml.Save($ManifestPath)

    $env:CGO_ENABLED = "0"
    $env:GOOS = "windows"
    $env:GOARCH = $Arch

    $GuiLdFlags = "-s -w -H=windowsgui -X github.com/web-casa/divemakeup/internal/launcher.Version=$Version -X github.com/web-casa/divemakeup/internal/ui.AppVersion=$Version"
    $CliLdFlags = "-s -w -X github.com/web-casa/divemakeup/internal/launcher.Version=$Version -X github.com/web-casa/divemakeup/internal/ui.AppVersion=$Version"

    $AllBins = @("dive", "dive-approval", "dive-launcher", "dive-broker", "dive-supervisor", "dive-runtime", "dive-mcp", "dive-claude-bridge")
    foreach ($bin in @("dive", "dive-approval", "dive-launcher")) {
        Write-Host "  -> building ./cmd/$bin (windows/$Arch, windowsgui)"
        & $GoBin build -trimpath -ldflags="$GuiLdFlags" -o (Join-Path $StageDir "$bin.exe") "./cmd/$bin"
        if ($LASTEXITCODE -ne 0) { throw "build $bin failed" }
    }
    foreach ($bin in @("dive-broker", "dive-supervisor", "dive-runtime", "dive-mcp", "dive-claude-bridge")) {
        Write-Host "  -> building ./cmd/$bin (windows/$Arch)"
        & $GoBin build -trimpath -ldflags="$CliLdFlags" -o (Join-Path $StageDir "$bin.exe") "./cmd/$bin"
        if ($LASTEXITCODE -ne 0) { throw "build $bin failed" }
    }

    # Codex 7.3 P1: Sign & verify ALL 7 EXEs BEFORE archiving into Portable ZIP or MSIX!
    if ($HasSignCert) {
        foreach ($bin in $AllBins) {
            $exePath = Join-Path $StageDir "$bin.exe"
            & $SignToolPath sign /fd SHA256 /sha1 $ImportedCertThumbprint /tr "http://timestamp.digicert.com" /td SHA256 $exePath
            if ($LASTEXITCODE -ne 0) { throw "SignTool failed for $bin.exe" }
            & $SignToolPath verify /pa $exePath
            if ($LASTEXITCODE -ne 0) { throw "SignTool verify failed for $bin.exe" }
        }
    }

    if (Test-Path "LICENSE") { Copy-Item "LICENSE" (Join-Path $StageDir "LICENSE") -Force }
    if (Test-Path "THIRD_PARTY_NOTICES.md") { Copy-Item "THIRD_PARTY_NOTICES.md" (Join-Path $StageDir "THIRD_PARTY_NOTICES.md") -Force }
    if (Test-Path "README.md") { Copy-Item "README.md" (Join-Path $StageDir "README.md") -Force }

    $Artifacts = New-Object System.Collections.Generic.List[string]

    # 1. Portable ZIP (containing signed EXEs when signing is configured)
    $ZipName = "$StageName-portable.zip"
    $ZipPath = Join-Path $OutAbs $ZipName
    if (Test-Path $ZipPath) { Remove-Item $ZipPath -Force }
    Compress-Archive -Path $StageDir -DestinationPath $ZipPath -CompressionLevel Optimal
    Write-Host "  -> Wrote $ZipPath"
    $Artifacts.Add($ZipName)

    # 2. MSIX via Windows SDK MakeAppx.exe (normalized string path; Codex 7.3 P1)
    $MakeAppxPath = Resolve-SdkToolPath "makeappx.exe"
    if ($MakeAppxPath) {
        $MsixSuffix = if ($HasSignCert) { "" } else { "-unsigned" }
        $MsixName = "$StageName$MsixSuffix.msix"
        $MsixPath = Join-Path $OutAbs $MsixName
        if (Test-Path $MsixPath) { Remove-Item $MsixPath -Force }

        $MsixStage = Join-Path $WorkDir "msix-stage"
        New-Item -ItemType Directory -Force -Path (Join-Path $MsixStage "Assets") | Out-Null
        Copy-Item (Join-Path $StageDir "*.exe") $MsixStage -Force
        if (Test-Path (Join-Path $StageDir "local-llm")) {
            Copy-Item -Recurse -Force (Join-Path $StageDir "local-llm") (Join-Path $MsixStage "local-llm")
        }
        Copy-Item $ManifestPath $MsixStage -Force
        if (Test-Path (Join-Path $StageDir "LICENSE")) { Copy-Item (Join-Path $StageDir "LICENSE") $MsixStage -Force }
        if (Test-Path (Join-Path $StageDir "THIRD_PARTY_NOTICES.md")) { Copy-Item (Join-Path $StageDir "THIRD_PARTY_NOTICES.md") $MsixStage -Force }
        Copy-Item (Join-Path $AssetsDir "*.png") (Join-Path $MsixStage "Assets") -Force

        & $MakeAppxPath pack /d $MsixStage /p $MsixPath /o
        if ($LASTEXITCODE -ne 0) { throw "MakeAppx pack failed" }

        if ($HasSignCert) {
            & $SignToolPath sign /fd SHA256 /sha1 $ImportedCertThumbprint /tr "http://timestamp.digicert.com" /td SHA256 $MsixPath
            if ($LASTEXITCODE -ne 0) { throw "SignTool failed for MSIX" }
            & $SignToolPath verify /pa $MsixPath
            if ($LASTEXITCODE -ne 0) { throw "SignTool verify failed for MSIX" }
        }
        Write-Host "  -> Wrote $MsixPath"
        $Artifacts.Add($MsixName)
    } else {
        if ($RequireMsix) {
            throw "-RequireMsix specified but makeappx.exe was not found on host"
        }
        Write-Host "  -> makeappx.exe not found; skipped MSIX (portable ZIP + AppxManifest staging completed)"
    }

    # Emit SHA256SUMS strictly AFTER signing finishes.
    $SumLines = New-Object System.Collections.Generic.List[string]
    foreach ($art in $Artifacts) {
        $h = (Get-FileHash -Algorithm SHA256 -Path (Join-Path $OutAbs $art)).Hash.ToLowerInvariant()
        $SumLines.Add("$h  $art")
    }
    $SumPath = Join-Path $OutAbs "SHA256SUMS-windows-$Arch$FlavorSuffix.txt"
    Set-Content -Path $SumPath -Value $SumLines -Encoding Ascii
    Write-Host "  -> Wrote $SumPath"
} finally {
    if ($ImportedCertThumbprint) {
        Remove-Item "Cert:\CurrentUser\My\$ImportedCertThumbprint" -Force -ErrorAction SilentlyContinue
    }
    if (Test-Path $WorkDir) {
        Remove-Item -Recurse -Force $WorkDir -ErrorAction SilentlyContinue
    }
}
