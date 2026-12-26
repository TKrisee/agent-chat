# Unpacks the download and starts the app the way a double-click does, signs in,
# opens it a second time and quits it. The app's output is in its log file.
param([Parameter(Mandatory)][string]$Zip)
$ErrorActionPreference = 'Stop'
$folder = Join-Path $env:RUNNER_TEMP 'smoke download'
Expand-Archive $Zip $folder
$app = "$folder\Slop Machine.exe"
$log = "$env:LOCALAPPDATA\Slop Machine.log"
$data = Join-Path $env:RUNNER_TEMP 'smoke data'

function Await($what, $check) {
    for ($i = 0; $i -lt 120; $i++) {
        if ($found = & $check) { return $found }
        Start-Sleep -Milliseconds 500
    }
    throw "$what; the log says: $(Get-Content $log -Raw -ErrorAction Ignore)"
}

$first = Start-Process $app -ArgumentList '--no-browser', '--data-dir', "`"$data`"" -PassThru
$null = $first.Handle # or its exit code is lost
$link = Await 'the app gave no link' { if ("$(Get-Content $log -Raw -ErrorAction Ignore)" -match 'http://127\.0\.0\.1:\d+/\S*#t=\S+') { $Matches[0] } }
$base, $token = $link -split '/#t='
$origin = @{ Origin = $base }
$null = Invoke-RestMethod "$base/api/session" -Method Post -Headers ($origin + @{ Authorization = "Bearer $token" }) -SessionVariable session
$snapshot = Invoke-RestMethod "$base/api/snapshot" -WebSession $session
"Signed in. The snapshot has: $($snapshot.PSObject.Properties.Name -join ', ')"

$second = Start-Process $app -ArgumentList '--data-dir', "`"$data`"" -PassThru
$null = $second.Handle
if (-not $second.WaitForExit(60000) -or $second.ExitCode -ne 0) { throw 'the second start did not hand over to the running app' }
if ($first.HasExited) { throw 'the second start ended the running app' }
'The second start opened the browser and ended.'

$null = Invoke-RestMethod "$base/api/quit" -Method Post -Headers $origin -WebSession $session
if (-not $first.WaitForExit(60000) -or $first.ExitCode -ne 0) { throw "the app did not quit: exit code $($first.ExitCode)" }
'The app quit.'
