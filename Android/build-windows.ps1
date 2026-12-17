[CmdletBinding()]
param(
    [string]$AndroidHome = $(if ($env:ANDROID_HOME) { $env:ANDROID_HOME } else { 'D:\Tools\android-sdk' }),
    [string]$JavaHome = $(if (Test-Path 'D:\Tools\jdk-21\bin\javac.exe') { 'D:\Tools\jdk-21' } else { $env:JAVA_HOME }),
    [string]$NdkHome = $(if ($env:ANDROID_NDK_HOME) { $env:ANDROID_NDK_HOME } else { '' }),
    [string]$BuildToolsVersion = '35.0.0',
    [string]$PlatformApi = '35',
    [string]$Keystore = 'D:\Tools\android-keys\sharkode-release.jks',
    [string]$KeyAlias = 'sharkode',
    [string]$KeystorePass = $(if ($env:SHARKODE_KS_PASS) { $env:SHARKODE_KS_PASS } else { '' }),
    [string]$KeyPass = '',
    [string]$OutDir = ''
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

Add-Type -AssemblyName System.IO.Compression
Add-Type -AssemblyName System.IO.Compression.FileSystem

$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
if (-not $OutDir) {
    $OutDir = Join-Path $repoRoot 'build\Sharkode-Android'
}
if (-not $NdkHome) {
    $candidateNdk = Join-Path $AndroidHome 'ndk\27.2.12479018'
    if (Test-Path $candidateNdk) {
        $NdkHome = $candidateNdk
    } else {
        $candidateLegacy = Join-Path $AndroidHome 'android-ndk-r27c'
        if (Test-Path $candidateLegacy) { $NdkHome = $candidateLegacy }
    }
}

$buildToolsDir = Join-Path $AndroidHome "build-tools\$BuildToolsVersion"
$androidJar = Join-Path $AndroidHome "platforms\android-$PlatformApi\android.jar"

foreach ($req in @(
    (Join-Path $JavaHome 'bin\javac.exe'),
    (Join-Path $JavaHome 'bin\jar.exe'),
    (Join-Path $buildToolsDir 'aapt2.exe'),
    (Join-Path $buildToolsDir 'd8.bat'),
    (Join-Path $buildToolsDir 'zipalign.exe'),
    (Join-Path $buildToolsDir 'apksigner.bat'),
    $androidJar,
    (Join-Path $NdkHome 'source.properties')
)) {
    if (-not (Test-Path $req)) {
        throw "Required build tool or file not found: $req"
    }
}

# Resolve keystore password from sidecar file outside repo if not passed via CLI/env
if (-not $KeystorePass) {
    $passFile = Join-Path (Split-Path $Keystore -Parent) 'keystore.pass'
    if (Test-Path $passFile) {
        $KeystorePass = (Get-Content -Raw $passFile).Trim()
    }
}
if (-not (Test-Path $Keystore)) {
    throw "Keystore not found: $Keystore"
}
if (-not $KeystorePass) {
    throw "Keystore password not provided. Set -KeystorePass, `$env:SHARKODE_KS_PASS, or place it in keystore.pass alongside the keystore."
}
if (-not $KeyPass) {
    $KeyPass = $KeystorePass
}

# Process-scoped tool environment (preserves global JAVA_HOME)
$gopath = (go env GOPATH).Trim()
$env:JAVA_HOME = $JavaHome
$env:ANDROID_HOME = $AndroidHome
$env:ANDROID_NDK_HOME = $NdkHome
$env:PATH = "$(Join-Path $JavaHome 'bin');$(Join-Path $gopath 'bin');$env:PATH"

$gomobileExe = (Get-Command gomobile -ErrorAction Stop).Source
$gobindExe = (Get-Command gobind -ErrorAction Stop).Source

function Invoke-Checked {
    param([string]$FilePath, [string[]]$ArgumentList)
    $safeArgs = $ArgumentList | ForEach-Object { if ($_ -match '^pass:') { 'pass:***' } else { $_ } }
    Write-Host ">> $FilePath $($safeArgs -join ' ')"
    & $FilePath @ArgumentList
    if ($LASTEXITCODE -ne 0) {
        throw "Command failed with exit code ${LASTEXITCODE}: $FilePath"
    }
}

function Get-StringSha256 {
    param([string]$Text)
    $bytes = [System.Text.Encoding]::UTF8.GetBytes($Text)
    $hash = [System.Security.Cryptography.SHA256]::HashData($bytes)
    return ([System.BitConverter]::ToString($hash) -replace '-', '').ToLowerInvariant()
}

function Extract-ZipEntry {
    param([string]$ZipPath, [string]$EntryName, [string]$DestPath)
    $zip = [System.IO.Compression.ZipFile]::OpenRead($ZipPath)
    try {
        $entry = $zip.GetEntry($EntryName)
        if (-not $entry) { throw "Zip entry '$EntryName' not found in $ZipPath" }
        $parent = Split-Path $DestPath -Parent
        if ($parent) { New-Item -ItemType Directory -Force -Path $parent | Out-Null }
        [System.IO.Compression.ZipFileExtensions]::ExtractToFile($entry, $DestPath, $true)
    } finally {
        $zip.Dispose()
    }
}

function Add-ZipEntry {
    param([string]$ZipPath, [string]$SourceFile, [string]$EntryName)
    $zip = [System.IO.Compression.ZipFile]::Open($ZipPath, [System.IO.Compression.ZipArchiveMode]::Update)
    try {
        $existing = $zip.GetEntry($EntryName)
        if ($existing) { $existing.Delete() }
        [System.IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, $SourceFile, $EntryName, [System.IO.Compression.CompressionLevel]::Optimal) | Out-Null
    } finally {
        $zip.Dispose()
    }
}

$depsDir = Join-Path $repoRoot 'build\android-deps'
New-Item -ItemType Directory -Force -Path $depsDir, $OutDir | Out-Null

$workDir = Join-Path $repoRoot ("build\.android-tmp-" + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force -Path (Join-Path $workDir 'classes'), (Join-Path $workDir 'dex'), (Join-Path $workDir 'assets'), (Join-Path $workDir 'payjava') | Out-Null

try {
    Write-Host '=== 1/7 Preparing assets & resources ==='
    Copy-Item (Join-Path $repoRoot 'Android\assets\*.agsl') (Join-Path $workDir 'assets') -Force
    Copy-Item (Join-Path $repoRoot 'Web\media\wordmark.png') (Join-Path $workDir 'assets\wordmark.png') -Force
    Copy-Item (Join-Path $repoRoot 'Assets.xcassets\Ocean.dataset\scene.html') (Join-Path $workDir 'assets\ocean.html') -Force
    Copy-Item (Join-Path $repoRoot 'ThirdParty\DistortionWavesKit\LICENSE') (Join-Path $workDir 'assets\DistortionWavesKit-LICENSE') -Force
    Copy-Item (Join-Path $repoRoot 'Android\res') (Join-Path $workDir 'res') -Recurse -Force

    Write-Host '=== 2/7 Ensuring Maven dependencies ==='
    $mavenJars = @(
        'com/google/zxing/core/3.5.3/core-3.5.3',
        'com/squareup/okhttp3/okhttp/3.14.9/okhttp-3.14.9',
        'com/squareup/okio/okio/1.17.2/okio-1.17.2'
    )
    foreach ($artifact in $mavenJars) {
        $leaf = ($artifact -split '/')[-1] + '.jar'
        $jarPath = Join-Path $depsDir $leaf
        if (-not (Test-Path $jarPath)) {
            $tmp = Join-Path $workDir 'dep.jar'
            Invoke-WebRequest -Uri "https://repo.maven.apache.org/maven2/$artifact.jar" -OutFile $tmp -UseBasicParsing
            Move-Item $tmp $jarPath -Force
        }
    }

    $alipayAar = Join-Path $depsDir 'alipay-15.8.43.aar'
    if (-not (Test-Path $alipayAar)) {
        $tmp = Join-Path $workDir 'sdk.aar'
        Invoke-WebRequest -Uri 'https://repo.maven.apache.org/maven2/com/alipay/sdk/alipaysdk-android/15.8.43/alipaysdk-android-15.8.43.aar' -OutFile $tmp -UseBasicParsing
        Move-Item $tmp $alipayAar -Force
    }
    $alipaySha = (Get-FileHash $alipayAar -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($alipaySha -ne '03b04da937d7a44f9331ea1004fc2a396391967e468f143770e49a11242e3669') {
        throw "Alipay AAR SHA-256 mismatch: $alipaySha"
    }

    $alipayDir = Join-Path $workDir 'alipay'
    New-Item -ItemType Directory -Force -Path $alipayDir | Out-Null
    $zip = [System.IO.Compression.ZipFile]::OpenRead($alipayAar)
    try {
        foreach ($entry in $zip.Entries) {
            if ($entry.FullName -eq 'classes.jar' -or $entry.FullName -eq 'AndroidManifest.xml' -or ($entry.FullName.StartsWith('res/') -and -not $entry.FullName.EndsWith('/'))) {
                $dest = Join-Path $alipayDir ($entry.FullName -replace '/', '\')
                $parent = Split-Path $dest -Parent
                New-Item -ItemType Directory -Force -Path $parent | Out-Null
                [System.IO.Compression.ZipFileExtensions]::ExtractToFile($entry, $dest, $true)
            }
        }
    } finally {
        $zip.Dispose()
    }

    Write-Host '=== 3/7 Merging AndroidManifest & linking resources (aapt2) ==='
    $appXml = New-Object System.Xml.XmlDocument
    $appXml.PreserveWhitespace = $false
    $appXml.Load((Join-Path $repoRoot 'Android\AndroidManifest.xml'))
    $sdkXml = New-Object System.Xml.XmlDocument
    $sdkXml.Load((Join-Path $alipayDir 'AndroidManifest.xml'))

    $queriesNode = $sdkXml.DocumentElement.SelectSingleNode('queries')
    if ($queriesNode) {
        $importedQueries = $appXml.ImportNode($queriesNode, $true)
        $appXml.DocumentElement.PrependChild($importedQueries) | Out-Null
    }
    $appNode = $appXml.DocumentElement.SelectSingleNode('application')
    $sdkAppNode = $sdkXml.DocumentElement.SelectSingleNode('application')
    if ($sdkAppNode) {
        foreach ($child in $sdkAppNode.ChildNodes) {
            if ($child.NodeType -eq [System.Xml.XmlNodeType]::Element) {
                $appNode.AppendChild($appXml.ImportNode($child, $true)) | Out-Null
            }
        }
    }
    $mergedManifest = Join-Path $workDir 'merged.xml'
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
    $xmlWriterSettings = New-Object System.Xml.XmlWriterSettings
    $xmlWriterSettings.Encoding = $utf8NoBom
    $xmlWriterSettings.Indent = $false
    $writer = [System.Xml.XmlWriter]::Create($mergedManifest, $xmlWriterSettings)
    try { $appXml.Save($writer) } finally { $writer.Close() }

    $aapt2 = Join-Path $buildToolsDir 'aapt2.exe'
    Invoke-Checked $aapt2 @('compile', '--dir', (Join-Path $alipayDir 'res'), '-o', (Join-Path $workDir 'payres.zip'))
    Invoke-Checked $aapt2 @('compile', '--dir', (Join-Path $workDir 'res'), '-o', (Join-Path $workDir 'res.zip'))
    Invoke-Checked $aapt2 @(
        'link',
        (Join-Path $workDir 'payres.zip'),
        (Join-Path $workDir 'res.zip'),
        '-I', $androidJar,
        '--manifest', $mergedManifest,
        '--java', (Join-Path $workDir 'payjava'),
        '--extra-packages', 'com.alipay.sdk',
        '-A', (Join-Path $workDir 'assets'),
        '-o', (Join-Path $workDir 'app.zip')
    )

    Write-Host '=== 4/7 Building/loading Go Peer AAR (gomobile) ==='
    $peerDir = Join-Path $repoRoot 'Peer'
    $hashLines = New-Object System.Collections.Generic.List[string]
    $pionFiles = Get-ChildItem -Recurse (Join-Path $peerDir 'pionice') -File |
        Where-Object { $_.Extension -eq '.go' -or $_.Name -eq 'go.mod' -or $_.Name -eq 'go.sum' } |
        Sort-Object FullName
    $peerInputs = @()
    $peerInputs += $pionFiles
    $peerInputs += (Get-ChildItem $peerDir -File -Filter '*.go' | Sort-Object FullName)
    $peerInputs += (Get-Item (Join-Path $peerDir 'go.mod'), (Join-Path $peerDir 'go.sum'), (Join-Path $NdkHome 'source.properties'), $gomobileExe, $gobindExe, $PSCommandPath)
    foreach ($f in $peerInputs) {
        $h = (Get-FileHash $f.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
        $hashLines.Add("$h $($f.Name)")
    }
    Push-Location $peerDir
    try {
        $hashLines.Add((go version))
        $hashLines.Add((go env GOFLAGS GOEXPERIMENT GOWORK) -join "`n")
    } finally {
        Pop-Location
    }
    $peerKey = Get-StringSha256 ($hashLines -join "`n")
    $peerCache = Join-Path $depsDir "peer-$peerKey.aar"
    $peerAar = Join-Path $workDir 'peer.aar'

    if (-not (Test-Path $peerCache) -or (Get-Item $peerCache).Length -eq 0) {
        Write-Host "Building peer.aar (cache miss: $peerKey)..."
        Push-Location $peerDir
        try {
            Invoke-Checked $gomobileExe @('bind', '-target=android/arm64', '-androidapi', '28', '-ldflags=-checklinkname=0 -s -w', '-o', $peerAar, '.')
        } finally {
            Pop-Location
        }
        $tmpCache = "$peerCache.$PID"
        Copy-Item $peerAar $tmpCache -Force
        Move-Item $tmpCache $peerCache -Force
    } else {
        Write-Host "Reusing cached peer.aar ($peerKey)"
        Copy-Item $peerCache $peerAar -Force
    }

    $peerJar = Join-Path $workDir 'peer.jar'
    $libGoJni = Join-Path $workDir 'lib\arm64-v8a\libgojni.so'
    Extract-ZipEntry -ZipPath $peerAar -EntryName 'classes.jar' -DestPath $peerJar
    Extract-ZipEntry -ZipPath $peerAar -EntryName 'jni/arm64-v8a/libgojni.so' -DestPath $libGoJni

    Write-Host '=== 5/7 Compiling Java & converting to DEX (javac + d8) ==='
    $javaSources = @(Get-ChildItem (Join-Path $repoRoot 'Android\src\cn\sharkode\mobile') -File -Filter '*.java' | Sort-Object FullName | ForEach-Object { $_.FullName })
    $javaSources += (Join-Path $workDir 'payjava\com\alipay\sdk\R.java')

    $depJars = @(
        (Join-Path $depsDir 'core-3.5.3.jar'),
        (Join-Path $depsDir 'okhttp-3.14.9.jar'),
        (Join-Path $depsDir 'okio-1.17.2.jar')
    )
    $classpath = (@($androidJar, $peerJar, (Join-Path $alipayDir 'classes.jar')) + $depJars) -join ';'

    $javacArgs = @('--release', '8', '-encoding', 'UTF-8', '-classpath', $classpath, '-d', (Join-Path $workDir 'classes')) + $javaSources
    Invoke-Checked (Join-Path $JavaHome 'bin\javac.exe') $javacArgs
    Invoke-Checked (Join-Path $JavaHome 'bin\jar.exe') @('cf', (Join-Path $workDir 'classes.jar'), '-C', (Join-Path $workDir 'classes'), '.')

    Invoke-Checked (Join-Path $buildToolsDir 'd8.bat') @(
        '--min-api', '28',
        '--lib', $androidJar,
        '--output', (Join-Path $workDir 'dex'),
        (Join-Path $workDir 'classes.jar'),
        $peerJar,
        (Join-Path $alipayDir 'classes.jar'),
        (Join-Path $depsDir 'okhttp-3.14.9.jar'),
        (Join-Path $depsDir 'okio-1.17.2.jar'),
        (Join-Path $depsDir 'core-3.5.3.jar')
    )

    Write-Host '=== 6/7 Packaging & aligning APK (zipalign) ==='
    $appZip = Join-Path $workDir 'app.zip'
    Add-ZipEntry -ZipPath $appZip -SourceFile $libGoJni -EntryName 'lib/arm64-v8a/libgojni.so'
    $dexFiles = Get-ChildItem (Join-Path $workDir 'dex') -File -Filter 'classes*.dex' | Sort-Object Name
    foreach ($dex in $dexFiles) {
        Add-ZipEntry -ZipPath $appZip -SourceFile $dex.FullName -EntryName $dex.Name
    }

    $alignedApk = Join-Path $workDir 'aligned.apk'
    Invoke-Checked (Join-Path $buildToolsDir 'zipalign.exe') @('-f', '4', $appZip, $alignedApk)

    Write-Host '=== 7/7 Signing & verifying APK (apksigner) ==='
    $ns = 'http://schemas.android.com/apk/res/android'
    $versionName = $appXml.DocumentElement.GetAttribute('versionName', $ns)
    $versionCode = $appXml.DocumentElement.GetAttribute('versionCode', $ns)
    $finalApk = Join-Path $OutDir "Sharkode-Android-arm64-v$versionName-$versionCode.apk"

    $apksigner = Join-Path $buildToolsDir 'apksigner.bat'
    $env:SHARKODE_KS_PASS_TMP = $KeystorePass
    $env:SHARKODE_KEY_PASS_TMP = $KeyPass
    try {
        Invoke-Checked $apksigner @(
            'sign',
            '--v2-signing-enabled', 'true',
            '--v3-signing-enabled', 'true',
            '--ks', $Keystore,
            '--ks-key-alias', $KeyAlias,
            '--ks-pass', 'env:SHARKODE_KS_PASS_TMP',
            '--key-pass', 'env:SHARKODE_KEY_PASS_TMP',
            '--out', $finalApk,
            $alignedApk
        )
    } finally {
        Remove-Item Env:SHARKODE_KS_PASS_TMP, Env:SHARKODE_KEY_PASS_TMP -ErrorAction SilentlyContinue
    }
    Invoke-Checked $apksigner @('verify', '--verbose', '--print-certs', $finalApk)

    $apkHash = (Get-FileHash $finalApk -Algorithm SHA256).Hash.ToLowerInvariant()
    $apkSizeMB = [math]::Round((Get-Item $finalApk).Length / 1MB, 2)
    Write-Host ""
    Write-Host "BUILD SUCCEEDED!"
    Write-Host "APK:    $finalApk ($apkSizeMB MB)"
    Write-Host "SHA256: $apkHash"
} finally {
    if (Test-Path $workDir) {
        Remove-Item -Recurse -Force $workDir -ErrorAction SilentlyContinue
    }
}
