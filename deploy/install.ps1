<#
install.ps1 - prepare a Windows PC for a Dendra miner: WSL 2 + Ubuntu, then deploy/install.sh inside it.

What this file is for. On Windows the miner runs inside WSL 2, and getting there by hand means: install
WSL, install a distribution, create its user, enable systemd, restart WSL, install Docker and the NVIDIA
toolkit inside, clone the repository, and only then run join.sh. This file walks that path and stops at
the first step that needs you (a restart, the first launch of the distribution). It runs the documented
Microsoft commands and then hands over to deploy/install.sh, which prepares the Linux side and hands
over to join.sh in turn.

What it does, in this order, and nothing else:
  1. reads the host: Windows build, administrator rights, the account, memory, free disk on the drive
     that holds the distribution, WSL itself, the distribution and its WSL version, systemd, the NVIDIA
     driver;
  2. installs WSL and the distribution when missing (wsl --install -d <Distro> --no-launch); a restart
     is then required, and this file says so and stops. Before it stops it leaves a one-time logon task that runs
     this file again after the restart (see "Resuming after a restart" below); without the task, run it again;
  3. asks you to open the distribution once from the Start menu when its Linux user does not exist yet
     (that first launch is where the user and password are created), and stops. A run the logon task started
     waits for that user to exist instead, and goes on;
  4. enables systemd in the distribution (/etc/wsl.conf, [boot] systemd=true) and restarts WSL, because
     Docker inside WSL is a systemd service;
  4b. outside the testnet and with -Judge, compares the memory the WSL VM sees with what a judge needs (with the node,
     unless -NoNode); when it is short it writes [wsl2] memory= into %UserProfile%\.wslconfig, keeping a copy of the
     file, and restarts WSL. It never lowers a setting, and leaves 4 GB to Windows;
  5. installs git and ssh-keygen inside the distribution and clones the repository into ~/dendra-network there (the
     mainnet's into ~/dendra-network-mainnet), with a marker in the clone's .git that tells install.sh the clone was
     made for this run (see "A clone made by install.ps1" in deploy/install.sh), and copies deploy/install.sh, with
     the probe and the pins next to it, into
     the clone's .git (dendra-installer): the copy of main for a first installation. A clone already there is
     fetched first; if its kit recorded docker/RELEASE_SIGNERS, the copy is the one of the newest release tag that
     file verifies (no older tag in its place), else the copy of main;
  6. runs that copy of install.sh with --yes inside the distribution (see that file for what it does: it decides
     the role of this PC with deploy/hw_probe.sh --role before it changes anything). The copy, not the clone's own
     deploy/install.sh: once the clone sits on an older release, that file is the older release's installer.
     Outside the testnet, and for a miner or a judge, it is told in DENDRA_WINDOWS_PORT_FORWARD (nat or mirrored)
     that this file carries the node's port from Windows;
  6b. outside the testnet and without -NoNode, unless install.sh refused: lets other nodes reach the node on TCP
     26656 (see "The node's port" below);
  7. registers a logon task that keeps the WSL virtual machine alive, unless install.sh refused this PC (exit 2).
     The task starts WSL again after a shutdown. After a Windows reboot it waits for your next sign-in.
     See "Windows startup" in deploy/README.md for the optional Task Scheduler setup. -NoKeepAlive skips this step;
  8. prints the command that reads this PC's health from Windows, and where its alert file lives: the hourly
     check runs inside the distribution, where nothing on the Windows desktop shows it. Outside the testnet, the
     commands that read the miner's containers and log instead. With a miner, also the command that opens the desktop
     application in the Windows browser (deploy/app/open_windows.ps1).

It changes nothing without -Yes: run it once without the switch and it prints the plan.
It is not meant to be run from a URL. Download it, read it, then run it from an administrator PowerShell
opened from your own account (WSL, the clone and the logon task belong to the account that runs this):

  powershell -ExecutionPolicy Bypass -File .\install.ps1            # plan only
  powershell -ExecutionPolicy Bypass -File .\install.ps1 -Yes       # do it
  ... -Yes -Light        read the chain from the public RPC instead of running a node (join.sh --remote-rpc)
  ... -Yes -Miner        mine without asking for the judge role (needs an NVIDIA card WSL can use: no mining
                         model runs on the CPU; deploy/hw_probe.sh --role decides)      ... -Yes -Validator
  ... -Yes -NoJudge      decline the judge seat on a PC that can judge (on the testnet the seat is on by default
                         there; recorded)                            ... -Yes -Judge (outside the testnet)
  ... -Yes -NoAutoUpdate accepted and without effect on the mainnet, where the daily signed update is always on
                         (on the testnet it turns the update off)
  ... -Yes -PayoutLock   (testnet) declare the payout address locked with its first declaration (cannot be
                         corrected later)
  ... -NoKeepAlive       do not register the logon task              ... -Distro <name>   (default Ubuntu)
  ... -NoResume          do not leave the resume task before the restart (run this file again by hand)
  ... -Network testnet   the network to join (install.sh --network): the mainnet by default once it is declared,
                         the testnet before
  ... -Yes -Owner dendra1...                           required for a miner outside the testnet; the model follows
      [-Judge|-NoJudge]                the card and the judge seat the memory unless named
      [-StakeMax <udndr>]                              here; relayed as --owner, --judge and --stake-max
  ... -Yes -NoNode       no node next to the miner (install.sh --no-node; the node runs by default)
  ... -Yes -NoUpnp       do not ask the router to open the node's port (also install.sh --no-upnp)
  ... -Yes -NoAutoStake  no automatic staking (install.sh --no-auto-stake)
  ... -Yes -NoGpu        give the engine no NVIDIA card, for a PC whose Docker cannot hand the card over, or one that
                         only judges (install.sh --no-gpu). --no-gpu is accepted here too.
  ... -Yes -PayoutAddress dendra1...   (testnet) where the Final Testnet Season pays this miner (install.sh
                         --payout-address, then join.sh, which verifies its checksum before anything changes; a key
                         not on this PC)
  ... -Yes -Gpus all     one miner per NVIDIA card (also accepts indices such as "0,2" or GPU UUIDs).
                         On mainnet each miner signs with its own machine key. -Owner is the payout wallet.
                         WSL 2 Docker must expose exactly the requested UUID to each container.
                         Cannot be combined with -NoGpu or -Validator.

The disk floor checked here is the miner's. Whether this PC can judge is decided by the RAM of the WSL
VM, which cannot be read before WSL exists; deploy/install.sh asks deploy/hw_probe.sh inside the
distribution, before installing anything, and applies the judge's higher floor only to a host that can
judge.

Resuming after a restart. With -Yes, when WSL has just been installed, this file copies itself to a folder of
%ProgramData% that only the LocalSystem account and Administrators can change (read back after it is set) and registers the task
"Dendra install resume". At your next logon, 30 seconds after, the task runs that copy with the same switches and
-Resume, as you, with administrator rights and no prompt, in a visible window that stays open. The task runs with
those rights, which is why the copy is not left where a program without them could edit it. A resumed run disables
the task when it starts, so an installation you abandon does not come back at every logon, and the task deletes
itself 14 days after it was registered. A run started by hand with -Yes removes the task and the copy, and so does
-Uninstall -Yes. After `wsl --update` (WSL is shut down, not Windows) this file starts itself again once in the
same window. -Resume is for the task: do not use it by hand.

One run at a time. A run with -Yes takes a lock (a Windows mutex of your logon session) before it reads or changes
anything, and lets it go when it ends, also when it stops at a restart or at the first launch. A second run started
while the first still works, by hand while the window of the task is open or the other way round, refuses, says why,
and changes nothing: it removes neither the task nor the copy. A run without -Yes only prints a plan and takes no lock.

Uninstall, the same way: plan first, nothing without -Yes.
  powershell -ExecutionPolicy Bypass -File .\install.ps1 -Uninstall              # plan only
  powershell -ExecutionPolicy Bypass -File .\install.ps1 -Uninstall -Yes         # do it
  ... -Uninstall -Yes -DeleteKeys   also delete the miner's keys, after a verified backup in the same run
  ... -Uninstall -Yes -KeepRegistration   a miner still registered (or whose registration cannot be read):
                                          remove the kit anyway and keep its keys (uninstall.sh --keep-registration)
It removes the kit of the network named by -Network; without it, the one the distribution holds (with two, it asks
which). On the testnet it runs deploy/uninstall.sh inside the distribution (see that file for what it removes and
what it keeps: the miner's keys always, unless -DeleteKeys). On another network it runs the clone's
deploy/uninstall.sh --network when that file knows the option, and otherwise removes the containers of the miner's
compose project, keeping its keys, state and passphrase file; -DeleteKeys is refused in that second case. It then
removes the node's port forwarding, and the logon task unless another Dendra kit still runs in there. It never
unregisters the distribution: `wsl --unregister` deletes everything in it, Docker volumes and keys included, and is
printed for you to run yourself once the backup is copied out.

The node's port. A miner needs no incoming connection: it dials out. On the testnet no port is opened. On another
network the node runs next to the miner by default and TCP 26656 is opened for it: a Windows firewall rule; a logon
task "Dendra node port forward" that runs with administrator rights, from a script only administrators can change,
and forwards the PC's port into WSL (not needed under mirrored networking, where a Hyper-V firewall rule is added
instead); and, unless -NoUpnp, a mapping asked to the router over UPnP. Behind carrier-grade NAT the mapping does not
reach the Internet and the node works with the connections it opens itself.

Exit codes: 0 done, or a step that needs you (restart, first launch, re-run) and says so - 1 a step failed
            2 refused (not administrator, another account, Windows too old, WSL 1, disk or memory under the
              floor, changes needed without -Yes; and install.sh's or uninstall.sh's own refusals)
            3 not measurable
#>
[CmdletBinding(PositionalBinding = $false)]
param(
  [switch]$Yes,
  [switch]$Light,
  [switch]$Miner,
  [switch]$Judge,
  [switch]$NoJudge,
  [switch]$NoAutoUpdate,
  [switch]$PayoutLock,
  [switch]$Validator,
  [switch]$NoNode,
  [switch]$NoUpnp,
  [switch]$NoAutoStake,
  [switch]$NoGpu,
  [switch]$NoKeepAlive,
  [switch]$NoResume,
  [switch]$Resume,
  [switch]$Uninstall,
  [switch]$DeleteKeys,
  [switch]$KeepRegistration,
  [ValidatePattern('^[A-Za-z0-9._-]{1,128}\z')][string]$Distro = "Ubuntu",
  [string]$ConfigUrl = "",
  [string]$RepoUrl = "https://github.com/DendraNetwork/dendra-network.git",
  [string]$Gpus = "",
  [string]$Network = "",
  [string]$PayoutAddress = "",
  [string]$Model = "",
  [string]$Owner = "",
  [string]$StakeMax = "",
  [ValidateRange(1024, 65535)][int]$PeerPort = 26656,
  [ValidateRange(1024, 65535)][int]$WanPort,
  [ValidateScript({ [int](($_ -split ':')[-1]) -ge 1024 -and [int](($_ -split ':')[-1]) -le 65535 })]
  [ValidatePattern('^([A-Za-z0-9.-]+|\[[A-Fa-f0-9:]+\]):[1-9][0-9]{0,4}\z')][string]$ExternalAddress,
  [Parameter(ValueFromRemainingArguments = $true)]
  [string[]]$RemainingArguments
)

function Refuse([string]$m) {
  Write-Host "  [refused] $m"
  if ($m -match '\b(disk|drive)\b') {
    Write-Host "  Run Get-PSDrive -PSProvider FileSystem. Free space on the drive that holds the Linux disk and check its Free column."
  } elseif ($m -match '\b(memory|RAM)\b') {
    Write-Host "  Run Get-CimInstance Win32_ComputerSystem and check TotalPhysicalMemory. Check the memory limit in .wslconfig."
  } elseif ($m -match 'WSL|distribution|distro') {
    Write-Host "  Run wsl -l -v from the installing account. Check that the distribution is listed with version 2."
  } else {
    Write-Host "  Check the account and options. Run Get-Help '$PSCommandPath' -Full and compare the command with the examples."
  }
}

# PowerShell reads a double-dash option as a positional argument.
if ($RemainingArguments.Count -gt 0) {
  if ($RemainingArguments.Count -ne 1 -or $RemainingArguments[0] -cne "--no-gpu") {
    Write-Error "Use named installer options. The only double-dash option accepted here is --no-gpu. Check the spelling with Get-Help '$PSCommandPath' -Full."
    exit 2
  }
  $NoGpu = $true
}

# begin network functions
function Get-NetworkDeclaration([string]$name) {
  # The networks deploy/networks/<name>.conf of the repository declares, with the two values this file needs from each
  # (dendra/onchain-staging/dendra_network_kit_test.sh holds this table equal to the declarations). A network is
  # declared once both values are written, at its genesis.
  switch -CaseSensitive ($name) {
    "testnet" { return @{ ChainId = "dendra-testnet"; ConfigUrl = "https://testnet-api.dendranetwork.com/network-info.txt" } }
    "mainnet" { return @{ ChainId = "dendra"; ConfigUrl = "https://api.dendranetwork.com/network-info.txt" } }
    default { return $null }
  }
}

function Test-Declared($d) { return [bool]($d -and $d.ChainId -and $d.ConfigUrl) }

function Resolve-Network($bound, [string]$network, [string]$configUrl) {
  # The network of this run and what goes with it, or why it is refused. Without -Network: the mainnet once it is
  # declared, the testnet before. Without -ConfigUrl: the address the network declares.
  $r = New-Object psobject -Property @{ Refusal = ""; Network = ""; ChainId = ""; ConfigUrl = ""; CloneDir = "" }
  if (-not $bound.ContainsKey("Network")) {
    $network = "testnet"
    if (Test-Declared (Get-NetworkDeclaration "mainnet")) { $network = "mainnet" }
  }
  $d = Get-NetworkDeclaration $network
  if (-not $d) { $r.Refusal = "-Network takes testnet or mainnet: this value is not a network this file installs."; return $r }
  if (-not (Test-Declared $d)) { $r.Refusal = "network $network is not declared yet: its chain id and the address of its network-info file are written at genesis (deploy/networks/$network.conf)."; return $r }
  if ($d.ConfigUrl -cnotmatch '^https://') { $r.Refusal = "the address network $network declares is not an https URL."; return $r }
  if (-not $bound.ContainsKey("ConfigUrl")) { $configUrl = $d.ConfigUrl }
  $r.Network = $network; $r.ChainId = $d.ChainId; $r.ConfigUrl = $configUrl
  # The directory deploy/install.sh clones into: the testnet's keeps its first name.
  $r.CloneDir = "dendra-network"
  if ($network -cne "testnet") { $r.CloneDir = "dendra-network-$network" }
  return $r
}

function Test-NetworkOptions([bool]$judge, [bool]$noJudge, [string]$model, [string]$owner, [string]$stakeMax) {
  # "" when the values may be put into the command line handed to install.sh, else why not. Each is checked over its
  # whole value (\z) and never printed when refused.
  if ($judge -and $noJudge) { return "-Judge and -NoJudge say the opposite: give one." }
  if ($model -and $model -cnotmatch '^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}\z') { return "-Model takes a model name (letters, digits, dot, underscore, colon, slash, dash): this value is not passed on." }
  if ($owner -and $owner -cnotmatch '^dendra1[02-9ac-hj-np-z]{38,90}\z') { return "-Owner takes a dendra1... address: this value is not passed on." }
  if ($stakeMax -and $stakeMax -cnotmatch '^(0|[1-9][0-9]{0,19})\z') { return "-StakeMax takes a whole number of udndr: this value is not passed on." }
  return ""
}

function Test-GpuOptions([bool]$given, [string]$gpus, [bool]$noGpu, [bool]$validator) {
  if (-not $given) { return "" }
  # The same alphabet as deploy/install.sh. The value stays one token through wsl.exe and bash.
  if ($gpus -cnotmatch '^(all|[0-9]+(,[0-9]+)*|GPU-[0-9a-f-]+(,GPU-[0-9a-f-]+)*)\z') {
    return "-Gpus takes all, a list of card indices (0,2) or a list of card UUIDs (GPU-...)."
  }
  if ($noGpu) { return "Choose either -Gpus or -NoGpu." }
  if ($validator) { return "-Gpus runs one miner per card. A validator is one node." }
  return ""
}

function Test-MinerOptions([string]$network, $bound) {
  # "" when the miner's options fit this network, else why not: what deploy/install.sh would refuse, said before
  # anything on Windows changes. The mainnet miner needs the owner's address.
  # The testnet kit takes neither -Model nor -StakeMax.
  if ($bound["Uninstall"]) { return "" }
  if ($network -ceq "testnet" -or $bound["Validator"]) {
    foreach ($name in @("Model", "StakeMax")) {
      if ($bound[$name]) { return "-$name applies to a miner of another network than the testnet: join.sh chooses the testnet's model itself, and a validator serves none." }
    }
    return ""
  }
  foreach ($name in @("PayoutAddress", "PayoutLock")) {
    if ($bound[$name]) { return "-$name is an option of the testnet kit: the miner of network $network does not take it." }
  }
  $missing = @()
  # The signed kit names the model from the card and the judge seat from RAM when neither seat option was passed.
  if ($bound["Model"] -ceq "auto") { $missing += "-Model <model id> (the served model, named: not auto), or no -Model" }
  if (-not $bound["Owner"]) { $missing += "-Owner dendra1... (the wallet that owns the miner and is paid its income, made on your own computer: the site's wallet)" }
  if ($missing.Count -gt 0) { return "a miner of network $network needs " + ($missing -join ", ") + "." }
  return ""
}
# end network functions

# The network of this run: -Network names it, as install.sh --network does. Refused before anything is read or changed.
$script:NetworkGiven = $PSBoundParameters.ContainsKey("Network")
$Selected = Resolve-Network $PSBoundParameters $Network $ConfigUrl
if ($Selected.Refusal) {
  Refuse "$($Selected.Refusal) Nothing was changed."
  exit 2
}
$Network = $Selected.Network; $ChainId = $Selected.ChainId; $ConfigUrl = $Selected.ConfigUrl; $CloneDir = $Selected.CloneDir
$OptionsRefused = Test-NetworkOptions ([bool]$Judge) ([bool]$NoJudge) $Model $Owner $StakeMax
if ($OptionsRefused) {
  Refuse "$OptionsRefused Nothing was changed."
  exit 2
}

# The payout address: -PayoutAddress is relayed to install.sh --payout-address, which relays it to join.sh. It
# travels inside a command line built as a string, so it is checked here first, as install.sh checks it: letters
# and digits only, over the whole value (\z: a final line break does not end it, as $ would allow), never printed
# when refused; a validator is paid nothing by the season. join.sh verifies its checksum before anything changes.
if ($PayoutAddress -and ($PayoutAddress -cnotmatch '^[A-Za-z0-9]{1,128}\z')) {
  Refuse "-PayoutAddress holds characters no address has: it is not passed on (the value is not printed). Nothing was changed."
  exit 2
}
if ($PayoutAddress -and $Validator) {
  Refuse "-PayoutAddress applies to a miner, not to -Validator. Nothing was changed."
  exit 2
}

$GpuRefused = Test-GpuOptions ($PSBoundParameters.ContainsKey("Gpus")) $Gpus ([bool]$NoGpu) ([bool]$Validator)
if ($GpuRefused) {
  Refuse "$GpuRefused Nothing was changed."
  exit 2
}
$MinerRefused = Test-MinerOptions $Network $PSBoundParameters
if ($MinerRefused) {
  Refuse "$MinerRefused Nothing was changed."
  exit 2
}

$ErrorActionPreference = "Continue"
# wsl.exe prints UTF-16 by default; with this variable the Store build prints UTF-8, which PowerShell
# 5.1 reads as text. The inbox build ignores it, which is one reason the inbox build is updated first.
$env:WSL_UTF8 = "1"
$Wsl = Join-Path $env:SystemRoot "System32\wsl.exe"
$WslConfigPath = Join-Path $env:USERPROFILE ".wslconfig"
$TaskName = "Dendra WSL keep-alive"
# The miner floors of deploy/install.sh, read here on the Windows drive that holds the distribution's
# disk: inside the VM `df` sees a sparse virtual disk, not the space left on that drive. The judge's
# higher disk floor is not applied here: it only concerns a host that can judge, which is decided by the
# RAM of the WSL VM -- unreadable before WSL exists. deploy/install.sh decides it inside the
# distribution with deploy/hw_probe.sh, before it installs anything, on this same drive (the drive is
# passed to it below).
$MinDiskGB = 12; if ($env:DENDRA_MIN_DISK_GB) { $MinDiskGB = [int]$env:DENDRA_MIN_DISK_GB }
$MinRamMB = 4000; if ($env:DENDRA_MIN_RAM_MB) { $MinRamMB = [int]$env:DENDRA_MIN_RAM_MB }

function Say([string]$m) { Write-Host $m }
function Warn([string]$m) { Write-Host "  [!] $m" }
$script:WslRc = 0
function WslRun([string[]]$a) {
  # Runs wsl.exe and returns what it printed (stdout and stderr), whatever the exit code; the code is
  # left in $script:WslRc. The text is for humans and for sentinels: decisions below never rest on
  # "the output is non-empty", because wsl.exe writes its own warnings on stderr and PowerShell wraps
  # them in error records -- a probe is answered by a line it can match, or it is not answered.
  $out = & $Wsl @a 2>&1
  $script:WslRc = $LASTEXITCODE
  $lines = @()
  foreach ($o in $out) {
    if ($o -is [System.Management.Automation.ErrorRecord]) { $lines += $o.Exception.Message } else { $lines += [string]$o }
  }
  return (($lines -join "`n").Trim())
}
function WslSh([string]$user, [string]$script) {
  # Runs a shell script inside the distribution and returns its exit code. The script travels as one
  # base64 argument: nothing is piped, so the CR LF and the byte-order mark that PowerShell 5.1 appends
  # to a piped string never reach sh, and `--exec` keeps the login shell from re-reading the text. The
  # `tr -d` also strips a CR that a Windows checkout of this file could have put into the here-strings.
  $b = [Convert]::ToBase64String([Text.Encoding]::ASCII.GetBytes($script))
  $cmd = "echo $b | base64 -d | tr -d '\r' | sh -s"
  if ($user) { & $Wsl -d $Distro -u $user --exec sh -c $cmd | Out-Host } else { & $Wsl -d $Distro --exec sh -c $cmd | Out-Host }
  return $LASTEXITCODE
}

# begin resume functions
# Resuming after a restart: the header of this file says what it does and why the copy of this file is kept where
# only administrators can change it.
$ResumeTaskName = "Dendra install resume"
$AdminSids = @("S-1-5-18", "S-1-5-32-544")
$ResumeFile = ""
# The folder comes from the system (the known folder of the common application data), never from the ProgramData
# variable: a variable is set per account and per process, and the task runs with administrator rights from this copy.
$ResumeBase = [Environment]::GetFolderPath("CommonApplicationData")
if ($ResumeBase) { $ResumeFile = Join-Path (Join-Path $ResumeBase "Dendra") "install.ps1" }
$SelfRunner = Join-Path $PSHOME "powershell.exe"
$script:ResumeWhy = ""
$script:DistroProbeText = ""

function Get-DistroUserState {
  # A distribution is usable once its first launch created a regular user (uid 1000). Before that,
  # `wsl -d <Distro>` starts the setup dialog, which this file must not drive blindly. The answer is
  # a sentinel on stdout -- `uid1000=<name>` or `uid1000=` -- never the mere presence of output.
  # Returns "ready", "uninitialized" or "unreachable"; what wsl.exe printed is left in $script:DistroProbeText.
  $u = WslRun @("-d", $Distro, "-u", "root", "--exec", "sh", "-c", 'echo uid1000=$(getent passwd 1000 | cut -d: -f1)')
  $script:DistroProbeText = $u
  if ($u -match '(?m)^uid1000=(\S+)\s*$') { return "ready" }
  if ($u -match '(?m)^uid1000=\s*$') { return "uninitialized" }
  return "unreachable"
}

function Wait-DistroAccount([int]$seconds, [int]$every) {
  # True once the first launch created the regular user, False when $seconds went by without it.
  $until = (Get-Date).AddSeconds($seconds)
  while ((Get-Date) -lt $until) {
    if ((Get-DistroUserState) -eq "ready") { return $true }
    Start-Sleep -Seconds $every
  }
  return $false
}

function Test-Plain([string]$value, [string]$pattern) {
  # A value that goes into a command line the task keeps: it matches the pattern over its whole length and
  # holds no line break (a pattern ending in a dollar sign lets a final line break through).
  return (($value -cmatch $pattern) -and $value.IndexOf([char]10) -lt 0 -and $value.IndexOf([char]13) -lt 0)
}

function Get-ResumeArguments {
  # The switches and values of this run, as the tokens of the command line the task (or a second run) uses.
  # Empty, with $script:ResumeWhy set, when a value is not safe to hand on. The caller adds -Resume.
  $script:ResumeWhy = ""
  $t = @("-Yes")
  if ($Light) { $t += "-Light" }
  if ($Miner) { $t += "-Miner" }
  if ($Validator) { $t += "-Validator" }
  if ($Judge) { $t += "-Judge" }
  if ($NoJudge) { $t += "-NoJudge" }
  if ($NoAutoUpdate) { $t += "-NoAutoUpdate" }
  if ($PayoutLock) { $t += "-PayoutLock" }
  if ($NoNode) { $t += "-NoNode" }
  if ($NoUpnp) { $t += "-NoUpnp" }
  if ($NoAutoStake) { $t += "-NoAutoStake" }
  if ($NoGpu) { $t += "-NoGpu" }
  if ($NoKeepAlive) { $t += "-NoKeepAlive" }
  if (-not (Test-Plain $Distro '^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$')) { $script:ResumeWhy = "-Distro holds characters the task does not pass on"; return @() }
  $t += @("-Distro", $Distro)
  if (-not (Test-Plain $ConfigUrl '^https?://[A-Za-z0-9._~:/-]+$')) { $script:ResumeWhy = "-ConfigUrl holds characters the task does not pass on"; return @() }
  $t += @("-ConfigUrl", $ConfigUrl)
  if (-not (Test-Plain $RepoUrl '^https://[A-Za-z0-9._~:/-]+$')) { $script:ResumeWhy = "-RepoUrl holds characters the task does not pass on"; return @() }
  $t += @("-RepoUrl", $RepoUrl)
  # Checked at the top of this file, over their whole value: letters, digits, dashes and commas only.
  if ($Gpus) { $t += @("-Gpus", $Gpus) }
  if ($PayoutAddress) { $t += @("-PayoutAddress", $PayoutAddress) }
  # Checked at the top of this file: one of the names it accepts, and the values of its options.
  if ($script:NetworkGiven) { $t += @("-Network", $Network) }
  if ($Model) { $t += @("-Model", $Model) }
  if ($Owner) { $t += @("-Owner", $Owner) }
  if ($StakeMax) { $t += @("-StakeMax", $StakeMax) }
  if ($PeerPort -and $PeerPort -ne 26656) { $t += @("-PeerPort", $PeerPort.ToString()) }
  if ($WanPort) { $t += @("-WanPort", $WanPort.ToString()) }
  if ($ExternalAddress) { $t += @("-ExternalAddress", $ExternalAddress) }
  return $t
}

function ConvertTo-TaskArguments([string[]]$tokens) {
  # Values go between double quotes, switches do not.
  $parts = @()
  foreach ($x in $tokens) { if ($x.StartsWith("-")) { $parts += $x } else { $parts += ('"' + $x + '"') } }
  return ($parts -join " ")
}

function Set-AdminOnlyRules($acl, [bool]$folder) {
  # Replaces every entry of an access list by Full control for the LocalSystem account and Administrators, and stops inheritance.
  $acl.SetAccessRuleProtection($true, $false)
  foreach ($r in @($acl.GetAccessRules($true, $false, [System.Security.Principal.SecurityIdentifier]))) { [void]$acl.RemoveAccessRuleSpecific($r) }
  $inherit = [System.Security.AccessControl.InheritanceFlags]::None
  if ($folder) { $inherit = [System.Security.AccessControl.InheritanceFlags]"ContainerInherit, ObjectInherit" }
  foreach ($s in $AdminSids) {
    $id = New-Object System.Security.Principal.SecurityIdentifier($s)
    $rule = New-Object System.Security.AccessControl.FileSystemAccessRule($id, [System.Security.AccessControl.FileSystemRights]::FullControl,
      $inherit, [System.Security.AccessControl.PropagationFlags]::None, [System.Security.AccessControl.AccessControlType]::Allow)
    $acl.AddAccessRule($rule)
  }
}

function Test-AdminOnlyAcl($acl) {
  # Read back: protected from inheritance, owned by the LocalSystem account or Administrators, and every entry allows one of them.
  # The owner counts: an owner can always rewrite the list.
  $owner = $acl.GetOwner([System.Security.Principal.SecurityIdentifier])
  if (-not $owner -or $AdminSids -notcontains $owner.Value) { return $false }
  if (-not $acl.AreAccessRulesProtected) { return $false }
  $rules = @($acl.GetAccessRules($true, $true, [System.Security.Principal.SecurityIdentifier]))
  if ($rules.Count -lt 1) { return $false }
  foreach ($r in $rules) {
    if ($r.AccessControlType -ne [System.Security.AccessControl.AccessControlType]::Allow) { return $false }
    if ($AdminSids -notcontains $r.IdentityReference.Value) { return $false }
  }
  return $true
}

function Protect-AdminOnly([string]$path, [bool]$folder) {
  # The access section alone is written (Set-Acl on what Get-Acl returns writes the audit section too, which
  # needs a privilege); the list and the owner are read back and judged by Test-AdminOnlyAcl.
  $access = [System.Security.AccessControl.AccessControlSections]::Access
  $both = [System.Security.AccessControl.AccessControlSections]"Access, Owner"
  if ($folder) { $acl = [System.IO.Directory]::GetAccessControl($path, $access) } else { $acl = [System.IO.File]::GetAccessControl($path, $access) }
  Set-AdminOnlyRules $acl $folder
  if ($folder) { [System.IO.Directory]::SetAccessControl($path, $acl) } else { [System.IO.File]::SetAccessControl($path, $acl) }
  if ($folder) { $back = [System.IO.Directory]::GetAccessControl($path, $both) } else { $back = [System.IO.File]::GetAccessControl($path, $both) }
  return (Test-AdminOnlyAcl $back)
}

function Install-ResumeCopy([string]$source) {
  # "" when the copy of this file is in place and changeable by administrators alone, else why it is not.
  if (-not $source -or -not (Test-Path -LiteralPath $source -PathType Leaf)) { return "this file was not started from a file on disk, so there is nothing to copy" }
  if (-not $ResumeFile) { return "the system gives no ProgramData folder for this account" }
  $dir = Split-Path -Parent $ResumeFile
  try {
    if (Test-Path -LiteralPath $dir) {
      $item = Get-Item -LiteralPath $dir -Force -ErrorAction Stop
      if (-not $item.PSIsContainer) { return "$dir exists and is not a folder" }
      if ($item.Attributes -band [System.IO.FileAttributes]::ReparsePoint) { return "$dir is a link, not a folder" }
    } else {
      New-Item -ItemType Directory -Path $dir -ErrorAction Stop | Out-Null
    }
    if (-not (Protect-AdminOnly $dir $true)) { return "the folder $dir does not read back as changeable by administrators alone" }
    # A resumed run is the copy: it is not copied onto itself.
    if ($source -ne $ResumeFile) { Copy-Item -LiteralPath $source -Destination $ResumeFile -Force -ErrorAction Stop }
    if (-not (Protect-AdminOnly $ResumeFile $false)) { return "the copy does not read back as changeable by administrators alone" }
  } catch {
    return "the copy could not be made ($($_.Exception.Message))"
  }
  return ""
}

function Get-ScheduledTaskUser {
  return [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
}

function Register-ResumeTask([string]$source) {
  # "" when the task is in place for the next logon, else why not. Nothing is registered unless the copy is.
  # $source is the file this run was started from.
  if ($NoResume) { return "-NoResume was given" }
  $tok = @(Get-ResumeArguments)
  if ($script:ResumeWhy) { return $script:ResumeWhy }
  $why = Install-ResumeCopy $source
  if ($why) { return $why }
  $line = '-NoProfile -ExecutionPolicy Bypass -NoExit -File "' + $ResumeFile + '" ' + (ConvertTo-TaskArguments $tok) + ' -Resume'
  $me = Get-ScheduledTaskUser
  try {
    $existing = $null
    try { $existing = Get-ScheduledTask -TaskName $ResumeTaskName -ErrorAction Stop } catch { }
    # A resumed run disabled its own task at the start: the next restart wakes it again.
    if ($existing -and $Resume) {
      Enable-ScheduledTask -TaskName $ResumeTaskName -ErrorAction Stop | Out-Null
      return ""
    }
    $action = New-ScheduledTaskAction -Execute "powershell.exe" -Argument $line
    $trigger = New-ScheduledTaskTrigger -AtLogOn -User $me
    $trigger.Delay = "PT30S"
    $trigger.EndBoundary = (Get-Date).AddDays(14).ToString("s")
    $principal = New-ScheduledTaskPrincipal -UserId $me -LogonType Interactive -RunLevel Highest
    $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit (New-TimeSpan -Hours 12) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -DeleteExpiredTaskAfter (New-TimeSpan -Days 1)
    Register-ScheduledTask -TaskName $ResumeTaskName -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force -ErrorAction Stop | Out-Null
  } catch {
    return "the task could not be registered ($($_.Exception.Message))"
  }
  return ""
}

function Remove-ResumeTask([bool]$onlyDisable) {
  # Quiet when there is nothing to remove. A run the task started only disables it: a task is not relied on to
  # survive its own deletion, and the 14 days of its trigger delete it.
  $found = $false
  try { if (Get-ScheduledTask -TaskName $ResumeTaskName -ErrorAction Stop) { $found = $true } } catch { }
  if (-not $found) { return }
  try {
    if ($onlyDisable) {
      Disable-ScheduledTask -TaskName $ResumeTaskName -ErrorAction Stop | Out-Null
      Say "  [i] the resume task '$ResumeTaskName' did its work: it is disabled and deletes itself in at most 14 days."
    } else {
      Unregister-ScheduledTask -TaskName $ResumeTaskName -Confirm:$false -ErrorAction Stop
      Say "  [OK] the resume task '$ResumeTaskName' is removed"
    }
  } catch {
    Warn ("the resume task '$ResumeTaskName' could not be " + $(if ($onlyDisable) { "disabled" } else { "removed" }) + ": " + $_.Exception.Message)
  }
}

function Remove-ResumeCopy([string]$running) {
  # The copy of this file kept for the task. Never the file this run is running from ($running).
  if (-not $ResumeFile -or $running -eq $ResumeFile) { return }
  if (Test-Path -LiteralPath $ResumeFile) { Remove-Item -LiteralPath $ResumeFile -Force -ErrorAction SilentlyContinue }
  $dir = Split-Path -Parent $ResumeFile
  if ((Test-Path -LiteralPath $dir) -and @(Get-ChildItem -LiteralPath $dir -Force -ErrorAction SilentlyContinue).Count -eq 0) {
    Remove-Item -LiteralPath $dir -Force -ErrorAction SilentlyContinue
  }
}

function Restart-Self([string]$self) {
  # Runs this file ($self) again, once, in a new PowerShell with the same switches, and returns that run's exit code.
  # $null when it cannot (not started from a file, a value not safe to hand on, or this already is the second run).
  if (-not $self) { return $null }
  if ($env:DENDRA_INSTALL_REEXEC -eq "1") { return $null }
  $tok = @(Get-ResumeArguments)
  if ($script:ResumeWhy) { return $null }
  if ($Resume) { $tok += "-Resume" }
  $env:DENDRA_INSTALL_REEXEC = "1"
  & $SelfRunner -NoProfile -ExecutionPolicy Bypass -File $self @tok
  return $LASTEXITCODE
}

# One run at a time. Two runs of this file in the same distribution would both run apt, git clone, install.sh and
# join.sh on the same files, and the logon task makes two runs likely (its window opens 30 seconds after logon while
# the reader may already have started the file by hand). The lock is a Windows mutex of this logon session, taken by a
# run with -Yes before anything is read or changed and released when the run ends, on every path, also in a window
# that stays open (-NoExit): a process keeps a mutex until it releases it or ends. It is released by Exit-SingleRun,
# in the `finally` that closes the file.
$RunLockName = "DendraInstallPs1"
$script:RunLock = $null
$script:RunLockWhy = ""

function Enter-SingleRun {
  # "acquired": this run holds the lock. "busy": another run of this file holds it. "inherited": this is the second
  # run that Restart-Self starts, whose first run holds the lock until it ends. "unknown": the lock could not be asked
  # (the reason is in $script:RunLockWhy); that is not a pass.
  $script:RunLockWhy = ""
  if ($env:DENDRA_INSTALL_REEXEC -eq "1") { return "inherited" }
  $m = $null
  try { $m = New-Object System.Threading.Mutex($false, $RunLockName) } catch { $script:RunLockWhy = $_.Exception.Message; return "unknown" }
  $got = $null
  # A run that was killed leaves its mutex abandoned: the next WaitOne takes it and raises this exception to say so.
  try { $got = $m.WaitOne(0) }
  catch [System.Threading.AbandonedMutexException] { $got = $true }
  catch { $script:RunLockWhy = $_.Exception.Message; $m.Dispose(); return "unknown" }
  if ($got -eq $true) { $script:RunLock = $m; return "acquired" }
  $m.Dispose()
  if ($got -eq $false) { return "busy" }
  $script:RunLockWhy = "WaitOne gave no answer"
  return "unknown"
}

function Exit-SingleRun {
  # Releases the lock this run holds, if it holds it. Quiet: it runs at the end of every path.
  if ($null -eq $script:RunLock) { return }
  try { $script:RunLock.ReleaseMutex() } catch { }
  try { $script:RunLock.Dispose() } catch { }
  $script:RunLock = $null
}
# end resume functions

# begin host functions
# Outside the testnet: the memory the WSL VM needs for a judge, the port other nodes reach the node on, and what
# -Uninstall reads inside the distribution.
# The judge's floor is the one deploy/hw_probe.sh applies (MOE_CPU_MIN_RAM_MB); with the node next to it, 3 GB more.
$JudgeRamMB = 26000
$JudgeNodeRamMB = 29 * 1024
$P2PPort = 26656
if ($PeerPort) { $P2PPort = $PeerPort }
$RouterPort = $P2PPort
if ($WanPort) { $RouterPort = $WanPort }
$ForwardTaskName = "Dendra node port forward"
$FirewallRuleName = "Dendra node P2P"
$HyperVRuleName = "DendraNodeP2P"
$UpnpDescription = "Dendra node"
# The identifier of the WSL virtual machine in the Hyper-V firewall, which filters it under mirrored networking.
$WslVmCreatorId = "{40E0AC32-46A5-438A-A0B2-2B479E8F2E90}"

function Get-CloneDir([string]$network) {
  # The clone's directory in the Linux home, as deploy/install.sh names it.
  if ($network -ceq "testnet") { return "dendra-network" }
  return "dendra-network-$network"
}

function Get-WslConfigValue([string]$content, [string]$key) {
  # The last value of a key of the [wsl2] section of a .wslconfig, or $null.
  $in = $false; $value = $null; $first = $true
  foreach ($line in ($content -split "`r?`n")) {
    $t = $line.Trim()
    # A byte-order mark, as the three characters this file reads it as, stands before the first line only.
    if ($first) { $t = $t.TrimStart([char]0xEF, [char]0xBB, [char]0xBF); $first = $false }
    if ($t.StartsWith("[")) { $in = ($t -match '^\[\s*wsl2\s*\]'); continue }
    if ($in -and $t -match ('^' + $key + '\s*=\s*(.*)$')) { $value = $Matches[1].Trim() }
  }
  return $value
}

function Get-WslConfigMemoryMB([string]$content) {
  # [wsl2] memory= in MB: 0 when there is none, -1 when there is one this file cannot read.
  $v = Get-WslConfigValue $content "memory"
  if ($null -eq $v) { return 0 }
  if ($v -notmatch '^([0-9]{1,12})\s*(B|KB|MB|GB|TB)?$') { return -1 }
  $n = [double]$Matches[1]
  $unit = 1
  switch ([string]$Matches[2]) { "KB" { $unit = 1KB } "MB" { $unit = 1MB } "GB" { $unit = 1GB } "TB" { $unit = 1TB } }
  return [int][math]::Min([math]::Floor($n * $unit / 1MB), [int]::MaxValue)
}

function Set-WslConfigMemory([string]$content, [int]$gb) {
  # The content with [wsl2] memory= at $gb GB. Every other line is kept as it is, with its own line end.
  $nl = "`r`n"
  if ($content.Contains("`n") -and -not $content.Contains("`r`n")) { $nl = "`n" }
  $new = "memory=${gb}GB"
  $parts = [regex]::Split($content, '(\r?\n)')
  $in = $false; $header = -1; $done = $false
  for ($i = 0; $i -lt $parts.Count; $i += 2) {
    $t = $parts[$i].Trim()
    if ($i -eq 0) { $t = $t.TrimStart([char]0xEF, [char]0xBB, [char]0xBF) }
    if ($t.StartsWith("[")) {
      $in = ($t -match '^\[\s*wsl2\s*\]')
      if ($in -and $header -lt 0) { $header = $i }
      continue
    }
    if ($in -and $t -match '^memory\s*=') { $parts[$i] = $new; $done = $true }
  }
  if ($done) { return ($parts -join "") }
  if ($header -ge 0) {
    $parts[$header] = $parts[$header] + $nl + $new
    return ($parts -join "")
  }
  $out = $content
  if ($out -and -not $out.EndsWith("`n")) { $out += $nl }
  return ($out + "[wsl2]" + $nl + $new + $nl)
}

function Read-WslConfig {
  # .wslconfig byte for byte (one character per byte), "" when there is none.
  if (-not (Test-Path -LiteralPath $WslConfigPath -PathType Leaf)) { return "" }
  return [Text.Encoding]::GetEncoding(28591).GetString([IO.File]::ReadAllBytes($WslConfigPath))
}

function Get-WslMemoryMB {
  # The memory the WSL VM sees (MemTotal of /proc/meminfo) in MB; -1 when it cannot be read.
  $o = WslRun @("-d", $Distro, "--exec", "sh", "-c", 'echo mem_kb=$(grep MemTotal: /proc/meminfo | tr -cd 0-9)')
  if ($o -match '(?m)^mem_kb=([0-9]{1,12})\s*$') { return [int][math]::Floor([double]$Matches[1] / 1024) }
  return -1
}

function Get-WslMemoryPlan([int]$seenMB, [int]$needMB, [int]$hostMB, [int]$configuredMB) {
  # What it takes for the WSL VM to see the memory asked for ($needMB). The answer is "ok", "unknown" (not read),
  # "restart" (the setting is already high enough), "raise" (to SettingGB) or "short" (this PC cannot give it and keep
  # 4 GB for Windows). The setting leaves 1.5 GB over the need, as the VM sees less than it is given.
  $gb = [int][math]::Ceiling(($needMB + 1536) / 1024)
  $action = "raise"
  if ($seenMB -lt 0) { $action = "unknown" }
  elseif ($seenMB -ge $needMB) { $action = "ok" }
  elseif ($configuredMB -ge ($gb * 1024)) { $action = "restart" }
  elseif (($gb * 1024) -gt ($hostMB - 4096)) { $action = "short" }
  return (New-Object psobject -Property @{ Action = $action; SettingGB = $gb })
}

function Invoke-MemoryStep([bool]$apply) {
  # Compares what the WSL VM sees with what a judge needs (and the node next to it), says it, and writes the setting
  # only when $apply (-Yes). It never lowers a setting, and never refuses: deploy/install.sh applies its own floor.
  $seen = Get-WslMemoryMB
  $content = Read-WslConfig
  $configured = [math]::Max(0, (Get-WslConfigMemoryMB $content))
  $need = $JudgeRamMB
  if (-not $NoNode) { $need = $JudgeNodeRamMB }
  $plan = Get-WslMemoryPlan $seen $need $HostRamMB $configured
  if ($plan.Action -eq "short" -and -not $NoNode) {
    $alone = Get-WslMemoryPlan $seen $JudgeRamMB $HostRamMB $configured
    if ($alone.Action -ne "short") {
      Warn "this PC cannot give the WSL VM the $need MB of a judge and a node together: the judge comes first. -NoNode leaves the node out."
      $need = $JudgeRamMB; $plan = $alone
    }
  }
  if ($plan.Action -eq "unknown") { Warn "the memory the WSL VM sees could not be read, so it is not compared with the $need MB a judge needs; deploy/install.sh measures it again."; return }
  if ($plan.Action -eq "ok") { Say "  memory of the WSL VM: $seen MB, enough for what is asked ($need MB)"; return }
  if ($plan.Action -eq "short") { Warn "this PC has $HostRamMB MB: it cannot give the WSL VM the $need MB a judge needs and keep 4 GB for Windows."; return }
  $gb = $plan.SettingGB
  if ($plan.Action -eq "raise") {
    Warn "the WSL VM sees $seen MB and a judge needs $need MB. Proposed: memory=${gb}GB under [wsl2] in $WslConfigPath, then wsl --shutdown, which stops everything running in WSL."
  } else {
    Warn "the WSL VM sees $seen MB and a judge needs $need MB, while $WslConfigPath already gives it $configured MB: wsl --shutdown, which stops everything running in WSL, makes it read the setting."
  }
  if (-not $apply) { Say "  Nothing was written and WSL was not stopped: a run with -Yes does both."; return }
  if ($plan.Action -eq "raise") {
    if ($content.Length -ge 2 -and (($content[0] -eq [char]0xFF -and $content[1] -eq [char]0xFE) -or ($content[0] -eq [char]0xFE -and $content[1] -eq [char]0xFF))) {
      Warn "$WslConfigPath is a UTF-16 file, which this file does not rewrite: add memory=${gb}GB under [wsl2] yourself, then run wsl --shutdown and this file again."
      return
    }
    try {
      if (Test-Path -LiteralPath $WslConfigPath) {
        $copy = $WslConfigPath + ".dendra-backup-" + (Get-Date -Format "yyyyMMdd-HHmmss")
        Copy-Item -LiteralPath $WslConfigPath -Destination $copy -ErrorAction Stop
        Say "  the file as it was is kept as $copy"
      }
      [IO.File]::WriteAllBytes($WslConfigPath, [Text.Encoding]::GetEncoding(28591).GetBytes((Set-WslConfigMemory $content $gb)))
    } catch {
      Warn "$WslConfigPath could not be written ($($_.Exception.Message)): add memory=${gb}GB under [wsl2] yourself, then run wsl --shutdown and this file again."
      return
    }
  }
  & $Wsl --shutdown | Out-Null
  $after = Get-WslMemoryMB
  if ($after -ge $need) { Say "  [OK] the WSL VM now sees $after MB"; return }
  if ($after -lt 0) { Warn "after the restart of WSL, the memory its VM sees could not be read."; return }
  Warn "after the restart of WSL, its VM still sees $after MB, under the $need MB asked: read $WslConfigPath."
}

function Test-MirroredNetworking {
  # Under mirrored networking WSL shares the addresses of the PC, and nothing is forwarded. Windows reads the setting
  # from build 22621 (Windows 11 22H2) on; before it the line has no effect and WSL stays behind NAT.
  if ($Build -lt 22621) { return $false }
  return ((Get-WslConfigValue (Read-WslConfig) "networkingMode") -eq "mirrored")
}

function Get-PortForwardMode {
  # What the installer inside WSL is told (DENDRA_WINDOWS_PORT_FORWARD): outside the testnet this file carries the
  # node's port from Windows, so the miner's kit leaves the router alone; "nat" or "mirrored" names how WSL is
  # reached. "" on the testnet and for a validator, whose ports are not handled here.
  if ($Network -ceq "testnet" -or $Validator) { return "" }
  if (Test-MirroredNetworking) { return "mirrored" }
  return "nat"
}

function Get-NetshPath {
  return (Join-Path ([Environment]::GetFolderPath("System")) "netsh.exe")
}

function Invoke-Netsh([string[]]$a) {
  return (& (Get-NetshPath) @a 2>&1)
}

function Get-UpnpCollection {
  # The port mappings of the router, as Windows reaches them over UPnP; $null when no router answers.
  try { return (New-Object -ComObject HNetCfg.NATUPnP).StaticPortMappingCollection } catch { return $null }
}

function Get-LanAddress {
  # The IPv4 address of this PC on the interface of its default route, "" when there is none to read.
  try {
    $r = Get-NetRoute -DestinationPrefix "0.0.0.0/0" -ErrorAction Stop | Sort-Object { $_.RouteMetric + $_.InterfaceMetric } | Select-Object -First 1
    $a = Get-NetIPAddress -InterfaceIndex $r.InterfaceIndex -AddressFamily IPv4 -ErrorAction Stop | Select-Object -First 1
    return [string]$a.IPAddress
  } catch { return "" }
}

function Test-InstalledNode([ValidateSet("on","off")][string]$mode = "on") {
  $line = WslRun @("-d", $Distro, "--exec", "sh", "-c", ('grep -x DENDRA_NODE_MODE=' + $mode + ' $HOME/dendra-miner/' + $ChainId + '/.env'))
  return ($script:WslRc -eq 0 -and $line -ceq ("DENDRA_NODE_MODE=" + $mode))
}

function Write-WanCandidate {
  # Only the mapping to this PC can supply the node's WAN address.
  $port = $P2PPort
  $address = Get-LanAddress
  if (-not $NoUpnp) {
    try {
      $m = (Get-UpnpCollection).Item($RouterPort, "TCP")
      if ($m.InternalClient -eq $address -and $m.InternalPort -eq $P2PPort -and $m.Enabled) {
        $address = [string]$m.ExternalIPAddress
        $port = $RouterPort
      }
    } catch { }
  }
  $ip = $null
  $value = ""
  if ([System.Net.IPAddress]::TryParse($address, [ref]$ip) -and $ip.AddressFamily -eq [System.Net.Sockets.AddressFamily]::InterNetwork) {
    $value = $ip.ToString() + ":" + $port
  }
  $write = 'd=$HOME/dendra-miner/CHAIN/windows; test -d "$d" || exit 1; umask 022; f=$(mktemp "$d/address.XXXXXX") || exit 1; echo VALUE > "$f" && chmod 0644 "$f" && mv -f "$f" "$d/address"'
  if ((WslSh "" ($write.Replace("CHAIN", $ChainId).Replace("VALUE", $value))) -ne 0) { Warn "the WAN candidate could not be saved in WSL" }
}

function Get-AppShortcutPath {
  return (Join-Path ([Environment]::GetFolderPath("Programs")) ("Dendra Miner (" + $Distro + ").lnk"))
}
function Install-AppShortcut {
  $winScript = (& $Wsl -d $Distro --cd "~" --exec wslpath -w "$CloneDir/deploy/app/open_windows.ps1" | Select-Object -First 1)
  if ($LASTEXITCODE -ne 0 -or !$winScript) { Fail "the miner app path could not be read from $Distro" }
  $link = Get-AppShortcutPath
  $shortcut = (New-Object -ComObject WScript.Shell).CreateShortcut($link)
  $shortcut.TargetPath = $SelfRunner
  $shortcut.Arguments = '-NoProfile -ExecutionPolicy Bypass -File "' + $winScript.Trim() + '" -Distro "' + $Distro + '"'
  $shortcut.Save()
}

function Get-AppLan {
  $lan = Get-LanAddress
  $parsed = [Net.IPAddress]::None
  if ($lan -match '^(10\.|192\.168\.|172\.(1[6-9]|2[0-9]|3[01])\.)' -and [Net.IPAddress]::TryParse($lan, [ref]$parsed)) { return $lan }
  return ""
}

function Remove-AppForward {
  $name = "Dendra Miner App $Distro"
  $rule = Get-NetFirewallRule -Name $name -ErrorAction SilentlyContinue
  $task = Get-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue
  if ($task) {
    Stop-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue
    Unregister-ScheduledTask -TaskName $name -Confirm:$false -ErrorAction Stop
  }
  if ($rule) {
    foreach ($ip in @(($rule | Get-NetFirewallAddressFilter).LocalAddress)) {
      if ($ip -match '^(10\.|192\.168\.|172\.(1[6-9]|2[0-9]|3[01])\.)') {
        [void](Invoke-Netsh @("interface","portproxy","delete","v4tov4","listenaddress=$ip","listenport=47860"))
      }
    }
    Remove-NetFirewallRule -Name $name -ErrorAction Stop
  }
  if ((Get-Command Get-NetFirewallHyperVRule -ErrorAction SilentlyContinue) -and (Get-NetFirewallHyperVRule -Name $name -ErrorAction SilentlyContinue)) {
    Remove-NetFirewallHyperVRule -Name $name -ErrorAction Stop
  }
  $scriptFile = Get-ForwardFile ("app-forward-" + $Distro + ".ps1")
  if ($scriptFile -and (Test-Path -LiteralPath $scriptFile)) { Remove-Item -LiteralPath $scriptFile -Force }
}

function Open-AppForward([string]$lan) {
  Remove-AppForward
  if (!$lan) { return }
  $name = "Dendra Miner App $Distro"
  if (Test-MirroredNetworking) {
    New-NetFirewallHyperVRule -Name $name -DisplayName $name -Direction Inbound -VMCreatorId $WslVmCreatorId -Protocol TCP -LocalPorts 47860 -LocalAddresses $lan -RemoteAddresses LocalSubnet -ErrorAction Stop | Out-Null
  } else {
    $forward = @(Invoke-Netsh @("interface","portproxy","show","v4tov4")) -join "`n"
    if ($forward -match ("(?m)^\s*(?:" + [regex]::Escape($lan) + "|0\.0\.0\.0)\s+47860\s")) {
      throw "An existing TCP 47860 forward uses this address. The Windows shortcut opens the app directly in WSL."
    }
    New-NetFirewallRule -Name $name -DisplayName $name -Direction Inbound -Protocol TCP -LocalPort 47860 -LocalAddress $lan -RemoteAddress LocalSubnet -Profile Private,Domain -Action Allow -ErrorAction Stop | Out-Null
    $why = Register-PortForward $lan 47860 $name ("app-forward-" + $Distro + ".ps1")
    if ($why) { throw $why }
  }
}

function Get-ForwardFile([string]$fileName = "port-forward.ps1") {
  # The script the forwarding task runs, next to the copy of this file kept for the resume, in the folder only
  # administrators can change. "" when the system gives no such folder.
  if (-not $ResumeFile) { return "" }
  return (Join-Path (Split-Path -Parent $ResumeFile) $fileName)
}

function Get-ForwardScript([string]$wslPath, [string]$netshPath, [string]$distribution, [int]$port, [string]$listen = "0.0.0.0") {
  # The text of that script: every minute, while the distribution runs (it never starts it), the PC's port is
  # forwarded to the address the distribution has now, which changes when WSL restarts.
  function q([string]$s) { return "'" + $s.Replace("'", "''") + "'" }
  $l = @(
    "# Written by deploy/install.ps1 and removed by its -Uninstall: forwards TCP $port of this PC into WSL.",
    'param([switch]$Once)',
    '$env:WSL_UTF8 = "1"',
    ('$wsl = ' + (q $wslPath)),
    ('$netsh = ' + (q $netshPath)),
    ('$distro = ' + (q $distribution)),
    ('$port = ' + $port),
    ('$P2PPort = ' + $P2PPort),
    ('$RouterPort = ' + $RouterPort),
    ('$ChainId = ' + (q $ChainId)),
    ('$NoUpnp = $' + ([bool]$NoUpnp).ToString()),
    ('$mirrored = $' + (Test-MirroredNetworking).ToString()),
    ('function Get-LanAddress {' + ${function:Get-LanAddress}.ToString() + '}'),
    ('function Get-UpnpCollection {' + ${function:Get-UpnpCollection}.ToString() + '}'),
    ('function WslSh {' + ${function:WslSh}.ToString() + '}'),
    ('function WslRun {' + ${function:WslRun}.ToString() + '}'),
    ('function Test-InstalledNode {' + ${function:Test-InstalledNode}.ToString() + '}'),
    ('function Write-WanCandidate {' + ${function:Write-WanCandidate}.ToString() + '}'),
    'function Warn([string]$s) { Write-Warning $s }',
    ('function Add-RouterMapping {' + ${function:Add-RouterMapping}.ToString() + '}'),
    'function Say([string]$s) { Write-Verbose $s }',
    ('$UpnpDescription = ' + (q $UpnpDescription)),
    ('$listen = ' + (q $listen)),
    'while ($true) {',
    '  $running = @(& $wsl --list --running --quiet 2>$null | ForEach-Object { ([string]$_).Trim() })',
    '  if (($running -contains $distro) -and ($listen -ne "0.0.0.0" -or (Test-InstalledNode))) {',
    '    if ($listen -eq "0.0.0.0") {',
    '      if (-not $NoUpnp) { Add-RouterMapping }',
    '      Write-WanCandidate',
    '    }',
    '    if (-not $mirrored) {',
    '      $out = (@(& $wsl -d $distro --exec ip -4 -o addr show dev eth0 2>$null) -join " ")',
    '      if ($out -match ''inet ((?:[0-9]{1,3}\.){3}[0-9]{1,3})/'') {',
    '        $ip = $Matches[1]',
    '        $now = ""',
    '        foreach ($x in @(& $netsh interface portproxy show v4tov4)) { if ([string]$x -match (''^\s*'' + [regex]::Escape($listen) + ''\s+'' + $port + ''\s+(\S+)\s+'' + $port + ''\s*$'')) { $now = $Matches[1] } }',
    '        if ($now -ne $ip) {',
    '          if ($now) { & $netsh interface portproxy delete v4tov4 "listenport=$port" "listenaddress=$listen" | Out-Null }',
    '          & $netsh interface portproxy add v4tov4 "listenport=$port" "listenaddress=$listen" "connectport=$port" "connectaddress=$ip" | Out-Null',
    '        }',
    '      }',
    '    }',
    '  }',
    '  if ($Once) { break }',
    '  Start-Sleep -Seconds 60',
    '}'
  )
  return (($l -join "`r`n") + "`r`n")
}

function Remove-PortForward {
  # The forwarding task, its script and the port proxy. Quiet when there is nothing of them.
  $task = $null
  try { $task = Get-ScheduledTask -TaskName $ForwardTaskName -ErrorAction Stop } catch { }
  if ($task) {
    Stop-ScheduledTask -TaskName $ForwardTaskName -ErrorAction SilentlyContinue
    try { Unregister-ScheduledTask -TaskName $ForwardTaskName -Confirm:$false -ErrorAction Stop; Say "  [OK] the task '$ForwardTaskName' is removed" }
    catch { Warn "the task '$ForwardTaskName' could not be removed: $($_.Exception.Message)" }
  }
  $f = Get-ForwardFile
  if ($f -and (Test-Path -LiteralPath $f)) { Remove-Item -LiteralPath $f -Force -ErrorAction SilentlyContinue }
  $shown = @(Invoke-Netsh @("interface", "portproxy", "show", "v4tov4")) -join "`n"
  if ($shown -match "(?m)^\s*0\.0\.0\.0\s+$P2PPort\s") {
    [void](Invoke-Netsh @("interface", "portproxy", "delete", "v4tov4", "listenport=$P2PPort", "listenaddress=0.0.0.0"))
  }
}

function Register-PortForward([string]$listen = "0.0.0.0", [int]$port = $P2PPort, [string]$taskName = $ForwardTaskName, [string]$fileName = "port-forward.ps1") {
  # "" when the task forwards the port, else why it does not. It runs with administrator rights (a port proxy needs
  # them), so its script is written where only administrators can change it, and read back as such.
  $f = Get-ForwardFile $fileName
  if (-not $f) { return "the system gives no ProgramData folder for this account" }
  $dir = Split-Path -Parent $f
  $me = Get-ScheduledTaskUser
  try {
    if (Test-Path -LiteralPath $dir) {
      $item = Get-Item -LiteralPath $dir -Force -ErrorAction Stop
      if (-not $item.PSIsContainer -or ($item.Attributes -band [System.IO.FileAttributes]::ReparsePoint)) { return "$dir is not a plain folder" }
    } else {
      New-Item -ItemType Directory -Path $dir -ErrorAction Stop | Out-Null
    }
    if (-not (Protect-AdminOnly $dir $true)) { return "the folder $dir does not read back as changeable by administrators alone" }
    $netsh = Get-NetshPath
    [IO.File]::WriteAllText($f, (Get-ForwardScript $Wsl $netsh $Distro $port $listen), [Text.Encoding]::ASCII)
    if (-not (Protect-AdminOnly $f $false)) {
      Remove-Item -LiteralPath $f -Force -ErrorAction SilentlyContinue
      return "the script does not read back as changeable by administrators alone"
    }
    $action = New-ScheduledTaskAction -Execute $SelfRunner -Argument ('-NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File "' + $f + '"')
    $trigger = New-ScheduledTaskTrigger -AtLogOn -User $me
    $principal = New-ScheduledTaskPrincipal -UserId $me -LogonType Interactive -RunLevel Highest
    $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit (New-TimeSpan -Seconds 0) -MultipleInstances IgnoreNew -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
    Stop-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue
    Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force -ErrorAction Stop | Out-Null
    Start-ScheduledTask -TaskName $taskName -ErrorAction Stop
  } catch {
    return $_.Exception.Message
  }
  return ""
}

function Add-RouterMapping {
  # Asks the router, over UPnP, to forward the node's port to this PC. A mapping made by something else is left.
  $c = Get-UpnpCollection
  $ip = Get-LanAddress
  if ($null -eq $c -or -not $ip) {
    Warn "no router answered over UPnP: forward TCP $P2PPort to this PC in the router's settings for other nodes to reach yours. Without it the node works with the connections it opens itself."
    return
  }
  $e = $null
  try { $e = $c.Item($RouterPort, "TCP") } catch { }
  if ($e -and ($e.Description -cne $UpnpDescription -or $e.InternalClient -ne $ip -or $e.InternalPort -ne $P2PPort)) {
    Warn "the router already forwards TCP $RouterPort ('$($e.Description)', to $($e.InternalClient)): it is left as it is."
    return
  }
  try {
    if ($e -and $e.Enabled) { return }
    if ($e) { $c.Remove($RouterPort, "TCP") }
    [void]$c.Add($RouterPort, "TCP", $P2PPort, $ip, $true, $UpnpDescription)
    Say "  [OK] the router forwards TCP $RouterPort to this PC ($ip), asked over UPnP"
  } catch {
    Warn "the router refused to forward TCP $P2PPort over UPnP ($($_.Exception.Message)): set it in the router's settings."
  }
}

function Open-NodePort {
  # Lets other nodes reach the node inside WSL on its TCP port ($P2PPort). It sets the Windows firewall, the
  # forwarding into WSL (not needed under mirrored networking) and, unless -NoUpnp, the router. A failure is reported and
  # the rest goes on, since the node works without incoming connections.
  try {
    if (Test-MirroredNetworking) {
      Remove-PortForward
      if (-not (Get-NetFirewallHyperVRule -Name $HyperVRuleName -ErrorAction SilentlyContinue)) {
        New-NetFirewallHyperVRule -Name $HyperVRuleName -DisplayName $FirewallRuleName -Direction Inbound -VMCreatorId $WslVmCreatorId -Protocol TCP -LocalPorts $P2PPort -ErrorAction Stop | Out-Null
      }
      $why = Register-PortForward
      if ($why) { Warn "the WAN address cannot be refreshed: $why" }
      Say "  [OK] mirrored networking: the Hyper-V firewall lets TCP $P2PPort into WSL"
    } else {
      if (-not (Get-NetFirewallRule -DisplayName $FirewallRuleName -ErrorAction SilentlyContinue)) {
        New-NetFirewallRule -DisplayName $FirewallRuleName -Direction Inbound -Protocol TCP -LocalPort $P2PPort -Action Allow -Profile Any -ErrorAction Stop | Out-Null
      }
      $why = Register-PortForward
      if ($why) { Warn "the port is not forwarded into WSL: $why" }
      else { Say "  [OK] TCP $P2PPort is allowed in and forwarded into WSL by the task '$ForwardTaskName'" }
    }
  } catch {
    Warn "the port is not opened on this PC: $($_.Exception.Message)"
  }
  if (-not $NoUpnp) { Add-RouterMapping }
}

function Test-NodePort {
  # True when something of the node's port is on this PC.
  $f = Get-ForwardFile
  if ($f -and (Test-Path -LiteralPath $f)) { return $true }
  try { if (Get-ScheduledTask -TaskName $ForwardTaskName -ErrorAction Stop) { return $true } } catch { }
  if (Get-NetFirewallRule -DisplayName $FirewallRuleName -ErrorAction SilentlyContinue) { return $true }
  if ((Get-Command Get-NetFirewallHyperVRule -ErrorAction SilentlyContinue) -and (Get-NetFirewallHyperVRule -Name $HyperVRuleName -ErrorAction SilentlyContinue)) { return $true }
  return $false
}

function Close-NodePort {
  # Gives back everything Open-NodePort made, and nothing else.
  Remove-PortForward
  if (Get-NetFirewallRule -DisplayName $FirewallRuleName -ErrorAction SilentlyContinue) {
    try { Remove-NetFirewallRule -DisplayName $FirewallRuleName -ErrorAction Stop; Say "  [OK] the firewall rule '$FirewallRuleName' is removed" }
    catch { Warn "the firewall rule '$FirewallRuleName' could not be removed: $($_.Exception.Message)" }
  }
  if ((Get-Command Get-NetFirewallHyperVRule -ErrorAction SilentlyContinue) -and (Get-NetFirewallHyperVRule -Name $HyperVRuleName -ErrorAction SilentlyContinue)) {
    try { Remove-NetFirewallHyperVRule -Name $HyperVRuleName -ErrorAction Stop }
    catch { Warn "the Hyper-V firewall rule '$HyperVRuleName' could not be removed: $($_.Exception.Message)" }
  }
  $c = Get-UpnpCollection
  if ($null -ne $c) {
    $e = $null
    try { $e = $c.Item($RouterPort, "TCP") } catch { }
    if ($e -and $e.Description -ceq $UpnpDescription -and $e.InternalClient -eq (Get-LanAddress) -and $e.InternalPort -eq $P2PPort) {
      try { $c.Remove($RouterPort, "TCP"); Say "  [OK] the router no longer forwards TCP $P2PPort" }
      catch { Warn "the router's forwarding of TCP $P2PPort could not be removed: $($_.Exception.Message)" }
    }
  }
}

# What -Uninstall reads inside the distribution: each answer is a line it can match. No quote in these commands:
# PowerShell 5.1 does not pass a quote on to a program as it is.
function Get-PresenceProbe {
  return 'echo kits=$(test -d $HOME/dendra-network && echo 1 || echo 0),$(test -d $HOME/dendra-network-mainnet && echo 1 || echo 0)'
}

function Get-CardNotice {
  if ($Network -cne "mainnet" -or $DistroState -ne "ready" -or $Gpus -or $NoGpu -or $Validator) { return }
  $probe = @'
root="$HOME/dendra-miner/$1"
[ ! -e "$root" ] && [ ! -L "$root" ] || exit 0
export PATH="${PATH}:/usr/lib/wsl/lib:/usr/local/nvidia/bin:/opt/nvidia/bin"
list="$(timeout 10 nvidia-smi -L 2>/dev/null)" || exit 0
printf 'cards=%s\n' "$(printf '%s\n' "$list" | grep -cE '^GPU [0-9]+:')"
'@
  # As in WslSh, use base64 so Windows PowerShell cannot strip the shell's quotes.
  $encoded = [Convert]::ToBase64String([Text.Encoding]::ASCII.GetBytes($probe.Replace([string][char]13, "")))
  $reading = WslRun @("-d", $Distro, "--exec", "sh", "-c", "echo $encoded | base64 -d | bash -s -- $ChainId")
  if ($script:WslRc -eq 0 -and $reading -cmatch '^cards=([2-9]|[1-9][0-9]+)\z') {
    "$($Matches[1]) NVIDIA cards detected in $Distro. Each supported card gets its own model, key and stake."
  }
}

function Get-UninstallProbe([string]$cloneDir, [string]$network) {
  # "present": the clone's uninstall.sh parses --network (an arm of its option switch; a docker --network elsewhere
  # in that file is not one).
  $u = '$HOME/' + $cloneDir + '/deploy/uninstall.sh'
  return ('if [ -r ' + $u + ' ] && grep -q -e ''^[[:space:]]*--network)'' ' + $u + '; then echo un=present; ' +
    'elif ! command -v docker >/dev/null 2>&1; then echo un=containers_0; ' +
    'elif ! slots=$(docker ps -aq --filter name=dendra-miner-mainnet-g); then echo un=unreadable; ' +
    'elif [ $(echo $slots | wc -w) -gt 0 ]; then echo un=slots; ' +
    'elif ids=$(docker ps -aq --filter label=com.docker.compose.project=dendra-miner-' + $network +
    '); then echo un=containers_$(echo $ids | wc -w); else echo un=unreadable; fi')
}

function Get-KeepAliveArguments([string]$distroName) {
  # WSL system services alone do not hold the VM open. Retry after wsl --shutdown.
  $inner = "while(1){{& '{0}' -d {1} --exec sleep infinity; Start-Sleep 30}}" -f $Wsl.Replace("'", "''"), $distroName
  return ('-NoProfile -NonInteractive -WindowStyle Hidden -Command "' + $inner + '"')
}

function Test-KeepAliveDistro($task) {
  return ($task -and @($task).Count -eq 1 -and @($task.Actions).Count -eq 1 -and
    $task.Actions[0].Arguments -eq (Get-KeepAliveArguments $Distro))
}

function Remove-LegacyDiskProbe([string]$driveRoot) {
  $probe = [IO.Path]::Combine($driveRoot, ".dendra-wsl-disk-probe")
  try {
    $dir = [IO.DirectoryInfo]::new($probe)
    if ($dir.Exists -and -not ($dir.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
      [IO.Directory]::Delete($probe, $false)
    }
  } catch [IO.IOException], [UnauthorizedAccessException] {
    # Keep a nonempty directory or one still in use.
  }
}

function Get-RunningProbe {
  return 'if ! command -v docker >/dev/null 2>&1; then echo run=0; elif ids=$(docker ps -q --filter name=dendra); then echo run=$(echo $ids | wc -w); else echo run=unreadable; fi'
}

function Get-InstalledNetwork {
  # The network whose clone the distribution holds: "testnet", "mainnet", "both", or "" (neither, or not read).
  $p = WslRun @("-d", $Distro, "--exec", "sh", "-c", (Get-PresenceProbe))
  if ($p -match '(?m)^kits=1,1\s*$') { return "both" }
  if ($p -match '(?m)^kits=1,0\s*$') { return "testnet" }
  if ($p -match '(?m)^kits=0,1\s*$') { return "mainnet" }
  return ""
}

function Get-RunningKitCount {
  # How many Dendra containers run inside the distribution; -1 when it cannot be read.
  $p = WslRun @("-d", $Distro, "--exec", "sh", "-c", (Get-RunningProbe))
  if ($p -match '(?m)^run=([0-9]{1,6})\s*$') { return [int]$Matches[1] }
  return -1
}
# end host functions

$Build = [Environment]::OSVersion.Version.Build
$IsAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
$WslState = "missing"; $DistroState = "missing"; $DistroVersion = "?"; $DistroErr = ""; $SystemdState = "unknown"; $KeepAliveState = "absent"; $Driver = "missing"
$Role = "judge"; if ($Validator) { $Role = "validator" } elseif ($Miner) { $Role = "miner" }
$FreeGB = "?"; $HostRamMB = "?"; $DriveLetter = "?"; $DriveWhy = ""

function Summary([string]$action) {
  Say ("DENDRA_INSTALL_PS_SUMMARY build={0} admin={1} wsl={2} distro={3} wsl_version={4} systemd={5} driver={6} keepalive={7} disk_gb={8} host_ram_mb={9} action={10}" -f `
    $Build, $IsAdmin, $WslState, $DistroState, $DistroVersion, $SystemdState, $Driver, $KeepAliveState, $FreeGB, $HostRamMB, $action)
}

# ---------------------------------------------------------------- one run at a time
# A run with -Yes takes the lock before it reads or changes anything, so that a second run, started by hand while the
# window of the logon task is working (or the other way round), refuses here and removes neither the task nor the copy.
# A run without -Yes only prints a plan and takes none. The `finally` that releases it closes this file.
# begin single-run site
$LockState = "none"
if ($Yes) { $LockState = Enter-SingleRun }
if ($LockState -eq "busy") {
  Refuse "another run of this file is already working on this PC (a window of the task '$ResumeTaskName', or a PowerShell you started). Two runs at once would change the same Linux distribution together. Let that run finish, or close its window, then run this file again. Nothing was changed."
  Summary "refused"; exit 2
}
if ($LockState -eq "unknown") {
  Refuse "whether another run of this file is working could not be asked ($script:RunLockWhy), and not knowing is not a pass. Nothing was changed."
  Summary "not_measurable"; exit 3
}
# end single-run site
try {
# ---------------------------------------------------------------- 1. read the host
Say "== [install] reading the host =="
if ($Resume) { Say "  (resumed by the logon task after the restart)" }
$cs = Get-CimInstance Win32_ComputerSystem
if ($null -ne $cs.TotalPhysicalMemory) { $HostRamMB = [math]::Floor($cs.TotalPhysicalMemory / 1MB) }
# The account. Names are not compared -- a Microsoft account reports `MicrosoftAccount\<mail>` where
# the profile is a short local name, and an RDP session reports the console user -- security ids are.
# When the console user cannot be resolved, the check says so instead of passing in silence.
$ConsoleSid = $null; $ConsoleUser = ""
if ($cs.UserName) {
  $ConsoleUser = $cs.UserName
  try { $ConsoleSid = (New-Object System.Security.Principal.NTAccount($cs.UserName)).Translate([System.Security.Principal.SecurityIdentifier]).Value } catch { $ConsoleSid = $null }
}
$MySid = [System.Security.Principal.WindowsIdentity]::GetCurrent().User.Value
$AccountCheck = "unknown (console session not resolvable)"
if ($ConsoleSid) { if ($ConsoleSid -eq $MySid) { $AccountCheck = "same account as the console session" } else { $AccountCheck = "different from the console session ($ConsoleUser)" } }

if ($Build -lt 19041) {
  Refuse "Windows build ${Build}: wsl --install needs Windows 10 version 2004 (build 19041) or Windows 11."
  Summary "refused"; exit 2
}
if (Test-Path $Wsl) {
  & $Wsl --status *> $null
  if ($LASTEXITCODE -eq 0) { $WslState = "inbox" }
  # `wsl --version` answers only on the Store build of WSL, which is the one that supports systemd.
  & $Wsl --version *> $null
  if ($LASTEXITCODE -eq 0) { $WslState = "present" }
}
if ($WslState -eq "present") {
  # `--list --verbose` carries the WSL generation of each distribution, which `--list --quiet` does
  # not: a distribution left on WSL 1 cannot run Docker, and systemd cannot be enabled in it.
  $list = WslRun @("--list", "--verbose")
  if ($script:WslRc -eq 0) {
    foreach ($line in ($list -split "`r?`n")) {
      $t = ($line.Trim() -replace '^\*\s*', '') -split '\s+'
      if ($t.Count -ge 3 -and $t[0] -eq $Distro) { $DistroState = "registered"; $DistroVersion = $t[$t.Count - 1] }
    }
  }
} elseif ($WslState -eq "inbox") {
  # The inbox build prints UTF-16 whatever WSL_UTF8 says; its answers are not read here. It is updated
  # first, and this file is run again.
  $DistroState = "unknown-until-wsl-is-updated"
}
# The drive that holds the distribution's virtual disk: registered distributions record their BasePath
# in the registry; before installation the drive is the one WSL will install to.
$DriveLetter = $env:LOCALAPPDATA.Substring(0, 1)
$DriveWhy = "where WSL installs"
if ($DistroState -eq "registered") {
  try {
    $reg = Get-ChildItem "HKCU:\Software\Microsoft\Windows\CurrentVersion\Lxss" -ErrorAction Stop | ForEach-Object { Get-ItemProperty $_.PSPath } | Where-Object { $_.DistributionName -eq $Distro } | Select-Object -First 1
    if ($reg -and $reg.BasePath) {
      $bp = [string]$reg.BasePath; if ($bp.StartsWith('\\?\')) { $bp = $bp.Substring(4) }
      if ($bp -match '^([A-Za-z]):') { $DriveLetter = $Matches[1].ToUpper(); $DriveWhy = "holds $Distro's disk" }
    }
  } catch { }
}
$driveFree = (Get-PSDrive -Name $DriveLetter).Free
if ($null -ne $driveFree) { $FreeGB = [math]::Floor($driveFree / 1GB) }

if ($DistroState -eq "registered" -and $DistroVersion -eq "2") {
  $DistroState = Get-DistroUserState
  if ($DistroState -eq "unreachable") { $DistroErr = $script:DistroProbeText }
}
if ($DistroState -eq "ready") {
  # `is-system-running` encodes the state in its exit code: `degraded` (a failed unit somewhere, common
  # under WSL) comes with a non-zero code and is a running systemd all the same. `--wait` holds until
  # startup is over, so a system still `starting` is not read as absent; `timeout` bounds that wait.
  # Read through a sentinel, anchored, so that a stray word in a wsl.exe diagnostic cannot match.
  $s = WslRun @("-d", $Distro, "--exec", "sh", "-c", 'echo sd=$(timeout 90 systemctl is-system-running --wait 2>/dev/null)')
  if ($s -match '(?m)^sd=(running|degraded)\s*$') { $SystemdState = "running" }
  elseif ($s -match '(?m)^sd=(\S+)\s*$') { $SystemdState = "off ($($Matches[1]))" }
  else { $SystemdState = "off" }
}
if (Test-Path (Join-Path $env:SystemRoot "System32\nvidia-smi.exe")) { $Driver = "present" }
$KeepAliveTask = $null
try {
  $KeepAliveTask = Get-ScheduledTask -TaskName $TaskName -ErrorAction Stop
  if ($KeepAliveTask) { $KeepAliveState = "registered" }
} catch { }
$ResumeState = "absent"
try { if (Get-ScheduledTask -TaskName $ResumeTaskName -ErrorAction Stop) { $ResumeState = "registered" } } catch { }

Say "  network       : $Network ($ChainId)"
Say "  Windows build : $Build"
Say "  administrator : $IsAdmin (account $env:USERNAME, $AccountCheck)"
Say "  memory        : $HostRamMB MB on the PC (the WSL VM gets about half unless %UserProfile%\.wslconfig sets [wsl2] memory=)"
Say "  free disk     : $FreeGB GB on ${DriveLetter}: ($DriveWhy)"
Say "  WSL           : $WslState"
Say "  distribution  : $DistroState ($Distro, WSL version $DistroVersion)"
Say "  systemd       : $SystemdState"
Say "  NVIDIA driver : $Driver (Windows side; the GPU reaches WSL through it)"
Say "  keep-alive    : $KeepAliveState"
Say "  resume task   : $ResumeState"

if (-not $IsAdmin) {
  Refuse "not running as administrator: installing WSL and registering the logon task need it. Right-click PowerShell, 'Run as administrator', then run this file again."
  Summary "refused"; exit 2
}
if ($ConsoleSid -and ($ConsoleSid -ne $MySid)) {
  Refuse "this PowerShell runs as '$env:USERNAME' while the console session belongs to '$ConsoleUser'. WSL distributions, the clone and the logon task are per account: they would land in the wrong one. Open the administrator PowerShell from the account that is logged on."
  Summary "refused"; exit 2
}

if ($Yes -and -not $Uninstall -and -not $Validator -and $Network -ceq "mainnet" -and $DistroState -eq "ready") {
  $minerProbe = 'd="$HOME/dendra-miner/CHAIN_ID"; if [ -e "$d/.env" ] || [ -L "$d/.env" ] || [ -e "$d/.kit-update.pending" ]; then echo miner=present; else echo miner=absent; fi'
  $miner = WslRun @("-d", $Distro, "--exec", "sh", "-c", $minerProbe.Replace("CHAIN_ID", $ChainId))
  if ($script:WslRc -ne 0 -or $miner -notmatch '(?m)^miner=absent\s*$') {
    if ($script:WslRc -eq 0 -and $miner -match '(?m)^miner=present\s*$') {
      Refuse "This mainnet miner is already installed. Run the kit updater:"
      Say "  wsl.exe -d $Distro --cd '~' -- bash $CloneDir/deploy/mainnet-miner/kit_update.sh --network mainnet"
    } else {
      Refuse "The installer could not check for an existing mainnet miner in $Distro."
    }
    Summary "refused"; exit 2
  }
}

# A run with -Yes ends what an earlier run left for the restart: the task and the copy of this file. A run the task
# started disables the task instead and keeps the copy it is running from (see Remove-ResumeTask).
if ($Yes) {
  Remove-ResumeTask ([bool]$Resume)
  if (-not $Resume) { Remove-ResumeCopy $PSCommandPath }
}

# ---------------------------------------------------------------- uninstall (-Uninstall)
# It comes before the install refusals on purpose: a PC whose disk or memory no longer clears the floors
# must still be able to remove what was installed. What this file put on the Windows side is the logon
# task; what was set up inside the distribution is undone by deploy/uninstall.sh, which measures what is
# there, prints its plan, and refuses what it cannot read (a validator, keys without a verified backup).
if ($Uninstall) {
  $OwnKeepAlive = Test-KeepAliveDistro $KeepAliveTask
  $UnArgs = ""
  if ($Yes) { $UnArgs = " --yes" }
  if ($DeleteKeys) { $UnArgs = $UnArgs + " --delete-keys" }
  if ($KeepRegistration) { $UnArgs = $UnArgs + " --keep-registration" }
  # Without -Network, the kit the distribution holds is the one removed; with two, the reader says which.
  if (-not $script:NetworkGiven -and $DistroState -eq "ready") {
    $found = Get-InstalledNetwork
    if ($found -eq "both") {
      Refuse "$Distro holds the kits of two networks (~/dendra-network and ~/dendra-network-mainnet): name the one to remove with -Network testnet or -Network mainnet. Nothing was changed."
      Summary "refused"; exit 2
    }
    if ($found) { $Network = $found; $CloneDir = Get-CloneDir $found }
  }
  $LinuxSide = "distribution not ready ($DistroState)"
  # The command carries no variable and no quote, like the install hand-over below.
  $ucmd = "bash $CloneDir/deploy/uninstall.sh" + $UnArgs
  if ($Network -cne "testnet") { $ucmd = "bash $CloneDir/deploy/uninstall.sh --network $Network" + $UnArgs }
  if ($DistroState -eq "ready" -and $Network -ceq "testnet") {
    # A sentinel on stdout, as for every probe of this file: the answer is a line it can match.
    $p = WslRun @("-d", $Distro, "--exec", "sh", "-c", 'if [ -r "$HOME/dendra-network/deploy/uninstall.sh" ]; then echo un=present; else echo un=absent; fi')
    if ($p -match '(?m)^un=present\s*$') { $LinuxSide = "present" }
    elseif ($p -match '(?m)^un=absent\s*$') { $LinuxSide = "no deploy/uninstall.sh in ~/dendra-network (a clone older than it, or no clone)" }
    else { $LinuxSide = "unreadable (wsl.exe answered: $p)" }
  } elseif ($DistroState -eq "ready") {
    # The clone's uninstall.sh when it knows --network; else the containers of the miner's compose project.
    $p = WslRun @("-d", $Distro, "--exec", "sh", "-c", (Get-UninstallProbe $CloneDir $Network))
    if ($p -match '(?m)^un=present\s*$') { $LinuxSide = "present" }
    elseif ($p -match '(?m)^un=slots\s*$') { $LinuxSide = "no deploy/uninstall.sh that can remove all card slots. Restore the release clone and run -Uninstall again" }
    elseif ($p -match '(?m)^un=containers_0\s*$') { $LinuxSide = "empty" }
    elseif ($p -match '(?m)^un=containers_[1-9][0-9]*\s*$') { $LinuxSide = "present"; $ucmd = "docker compose -p dendra-miner-$Network down" }
    else { $LinuxSide = "unreadable (wsl.exe answered: $p)" }
    if ($DeleteKeys -and ($LinuxSide -eq "empty" -or $ucmd -like "docker compose *")) {
      Refuse "-DeleteKeys: nothing in $Distro can delete the keys of the $Network miner with a verified backup first, so they are not deleted from here. They stay in the Docker volume dendra-$Network-miner-keys. Run -Uninstall without -DeleteKeys to stop and remove the miner. Nothing was changed."
      Summary "refused"; exit 2
    }
  }
  $PortThere = (Test-NodePort)
  Say ""
  Say "== [uninstall] plan ($Network) =="
  if ($LinuxSide -eq "present") { Say "  - inside ${Distro}: $ucmd" }
  elseif ($LinuxSide -eq "empty") { Say "  - inside ${Distro}: no container of the $Network miner; its keys and state, if any, are kept" }
  else { Say "  - inside ${Distro}: nothing run -- $LinuxSide" }
  if ($LinuxSide -eq "present" -and $ucmd -like "docker compose *") { Say "    (it removes the miner's containers; its keys, its state and its passphrase file are kept)" }
  if ($OwnKeepAlive) { Say "  - stop and remove the keep-alive task '$TaskName', unless a Dendra kit still runs inside $Distro" }
  if ($PortThere) { Say "  - remove the forwarding of the node's port (task, firewall rule, port proxy and router mapping)" }
  Say "  - Not done by this file: wsl --unregister $Distro. It deletes the whole distribution, its Docker"
  Say "    volumes included -- the miner's keys among them. Run it yourself, and only once the key backup that"
  Say "    deploy/uninstall.sh writes in the distribution has been copied out (it prints its path; from Windows"
  Say "    it is under \\wsl.localhost\$Distro\)."
  # Three outcomes for the Linux side, never two. `ran`: deploy/uninstall.sh ran and its exit code is the
  # answer. `empty`: nothing of the kit can be in the distribution (none registered, or its first launch
  # never happened). `notrun`: it could not be run, and what is inside is unknown (a distribution that did
  # not answer, an inbox WSL whose answers are not read, a probe that could not be read, a clone without the
  # file). Unknown is never "clean": the logon task is what keeps a miner or a validator in there alive.
  $rc = 0; $LinuxRun = "notrun"; $NotRunRc = 3
  if ($LinuxSide -eq "present" -and -not $Yes -and $ucmd -like "docker compose *") {
    # Nothing to ask for a plan: it is the line above, and without -Yes it waits.
    $rc = 2; $LinuxRun = "ran"
  } elseif ($LinuxSide -eq "present") {
    Say ""
    & $Wsl -d $Distro --cd "~" -- bash -lc $ucmd
    $rc = $LASTEXITCODE
    $LinuxRun = "ran"
  } elseif ($DistroState -eq "missing" -or $DistroState -eq "uninitialized" -or $LinuxSide -eq "empty") {
    $LinuxRun = "empty"
  } elseif ($LinuxSide -like "no deploy/uninstall.sh*") {
    # A reading: the clone is there or not, and this file has nothing to run in it. A refusal, not an unknown.
    $NotRunRc = 2
  }
  if ($LinuxRun -eq "notrun") {
    Say ""
    Say "  deploy/uninstall.sh was not run: $LinuxSide. What runs inside $Distro was not read, so the logon task"
    Say "  is kept -- it keeps alive whatever may still be running there."
    Summary ("uninstall_linux_not_run"); exit $NotRunRc
  }
  if (-not $Yes) {
    Say ""
    Say "  Nothing was done. Re-run with -Uninstall -Yes to apply the plan above."
    Summary "uninstall_planned"
    # uninstall.sh's own answer travels as it is when it is not "planned": 1 (it failed) and 3 (it could
    # not measure) are not a plan waiting for -Yes.
    if ($rc -eq 1 -or $rc -eq 3) { exit $rc }
    if ($rc -eq 0 -and -not $OwnKeepAlive) { exit 0 }
    exit 2
  }
  # The logon task keeps the VM -- and anything still running in it -- alive. It is removed only when
  # the Linux side came out clean: uninstall.sh ran and returned 0, or nothing of the kit can be there. A
  # refused uninstall (a validator, a backup that failed) leaves a node or a miner that still needs the VM.
  if ($rc -ne 0) {
    Say ""
    Say "  deploy/uninstall.sh exited with ${rc}: read its reason above. The logon task is kept, since what it keeps"
    Say "  alive may still be running."
    Summary ("uninstall_linux_exit_" + $rc); exit $rc
  }
  if ($Network -ceq "mainnet") {
    Remove-AppForward
    $link = Get-AppShortcutPath
    if (Test-Path -LiteralPath $link) { Remove-Item -LiteralPath $link -Force }
  }
  # Another network's kit may still run in there: the task that keeps the VM up stays for it.
  $left = 0
  if ($DistroState -eq "ready") { $left = Get-RunningKitCount }
  if ($PortThere -and ($Network -cne "testnet" -or $left -eq 0)) { Close-NodePort }
  if ($left -ne 0) {
    $still = "whether a Dendra container still runs inside $Distro could not be read"; if ($left -gt 0) { $still = "$left Dendra container(s) still run inside $Distro" }
    Say "  [i] ${still}: the logon task is kept."
  } elseif ($OwnKeepAlive) {
    try {
      $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction Stop
      if (Test-KeepAliveDistro $task) {
        if ($task.State -eq "Running") {
          Stop-ScheduledTask -TaskName $TaskName -ErrorAction Stop
        }
        Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction Stop
        $KeepAliveState = "removed"
        Say "  [OK] keep-alive task '$TaskName' removed"
      }
    } catch {
      # Fail is defined with the install steps, further down: this branch says it in its own words.
      Say "  [FAILED] Windows could not remove the logon task. Run Get-ScheduledTask as administrator and check the task under the installing account."
      Summary "failed"; exit 1
    }
  }
  if ($Network -ceq "mainnet" -and $DistroState -eq "ready" -and $left -eq 0 -and $KeepAliveState -ne "registered") {
    Remove-LegacyDiskProbe "C:\"
  }
  Summary "uninstalled"; exit 0
}
$TestnetMinerKit = "retired"
if ($TestnetMinerKit -ceq "retired" -and $Network -ceq "testnet" -and -not $Validator) {
  Refuse "The testnet miner kit has been retired. Use -Network mainnet to install a miner. Nothing was changed."
  Summary "refused"; exit 2
}
if ($DistroState -eq "registered" -and $DistroVersion -ne "2") {
  Refuse "$Distro runs as WSL $DistroVersion. systemd and Docker need WSL 2. Run: wsl --set-version $Distro 2 (this converts the distribution; it can take a while), then run this file again."
  Summary "refused"; exit 2
}
# The mainnet kit measures Docker's storage, which may be on a different drive.
if ("?" -eq $FreeGB -and ($Network -cne "mainnet" -or $Validator)) {
  Refuse "Free disk space on ${DriveLetter}: could not be read. The installer needs $MinDiskGB GB. Check the drive is connected."
  Summary "refused"; exit 2
}
if ($FreeGB -lt $MinDiskGB -and ($Network -cne "mainnet" -or $Validator)) {
  Refuse "free disk $FreeGB GB on ${DriveLetter}: is below the miner floor of $MinDiskGB GB (DENDRA_MIN_DISK_GB). The models, the images and the first build live on this drive inside the WSL disk."
  Summary "refused"; exit 2
}
if ($Role -ne "validator") {
  if ($Network -ceq "testnet") {
    Say "  [i] role: decided inside $Distro by deploy/hw_probe.sh --role, before deploy/install.sh installs anything there."
    Say "      A PC whose NVIDIA card WSL can use mines on it. Without one, the testnet runs no mining model on the CPU:"
    Say "      with enough RAM in the WSL VM (MOE_CPU_MIN_RAM_MB in deploy/hw_probe.sh) the PC joins as a judge on the"
    Say "      CPU, and -Miner is refused; with less, deploy/install.sh refuses. A judge needs the judge's disk floor"
    Say "      (DENDRA_MIN_DISK_GB_JUDGE in deploy/install.sh) on ${DriveLetter}:, a miner that cannot judge the miner floor."
  } else {
    Say "  [i] mining on $Network requires an NVIDIA card accessible to WSL. The kit selects the model from the card."
    Say "      Without a usable card, kit v1.0.2 can run a CPU judge if WSL has enough memory."
    Say "      Give -Owner the address of your wallet. On a GPU rig, the kit selects the judge seat from system memory."
    Say "      -Judge and -NoJudge set the seat explicitly. -StakeMax caps the stake."
  }
}
if ("?" -eq $HostRamMB) {
  Refuse "Windows could not read total memory. Linux needs $MinRamMB MB. Check that Windows management services are running."
  Summary "refused"; exit 2
}
if ([math]::Floor($HostRamMB / 2) -lt $MinRamMB) {
  Refuse "memory $HostRamMB MB: WSL gives its VM about half by default, under the $MinRamMB MB floor deploy/install.sh applies (DENDRA_MIN_RAM_MB). A larger share can be set in %UserProfile%\.wslconfig ([wsl2] memory=), but a PC this size will struggle with the first build."
  Summary "refused"; exit 2
}
if ($DistroState -eq "unreachable") {
  Refuse "wsl -d $Distro could not be asked (exit code $($script:WslRc)). What wsl.exe said:"
  Say ("         " + ($DistroErr -replace "`r?`n", "`n         "))
  Say "         Typical causes: virtualization disabled in the firmware, the Virtual Machine Platform feature off, a broken distribution. Run 'wsl -d $Distro' yourself to read the full message."
  Summary "not_measurable"; exit 3
}
# A URL travels to the distribution as an environment variable, never on a command line, so a query
# string is fine; what is refused is anything a shell could read as more than a URL.
if ($ConfigUrl -notmatch '^https?://[A-Za-z0-9._~:/%+?=&-]+$') {
  Refuse "-ConfigUrl carries characters this file will not pass on (value hidden). Omit -ConfigUrl to use the network declaration."
  Summary "refused"; exit 2
}

# ---------------------------------------------------------------- 2. plan
$Plan = @()
if ($WslState -eq "missing")           { $Plan += "install WSL and $Distro : wsl --install -d $Distro --no-launch  (then restart Windows and run this file again)" }
elseif ($WslState -eq "inbox")         { $Plan += "update WSL to the Store build (systemd needs it) : wsl --update  (then run this file again)" }
elseif ($DistroState -eq "missing")    { $Plan += "install $Distro : wsl --install -d $Distro --no-launch" }
if ($WslState -eq "missing" -and -not $NoResume) { $Plan += "before that restart: copy this file where only administrators can change it and register the one-time logon task '$ResumeTaskName', which runs it again with these options at your next logon (-NoResume skips it)" }
if ($WslState -eq "inbox") { $Plan += "after the update, this file starts itself again once in the same window" }
if ($WslState -eq "present" -and $DistroState -ne "ready") { $Plan += "open $Distro once from the Start menu to create its Linux user, then run this file again" }
if ($DistroState -eq "ready" -and $SystemdState -ne "running") { $Plan += "enable systemd in $Distro (/etc/wsl.conf [boot] systemd=true), then wsl --shutdown" }
$NeedsMemory = ($Network -cne "testnet" -and $Judge -and -not $Validator)
if ($NeedsMemory) { $Plan += "compare the memory the WSL VM sees with what a judge needs; when it is short, write [wsl2] memory= into $WslConfigPath (a copy of the file is kept) and run wsl --shutdown, which stops everything running in WSL" }
if ($DistroState -eq "ready")          { $Plan += "install git and ssh-keygen in $Distro if missing, clone $RepoUrl into ~/$CloneDir there, with a marker that tells install.sh the clone was made for this run (a clone already there is fetched), and copy deploy/install.sh, with its probe and pins, into the clone's .git (dendra-installer): of main for a first installation, of the newest release tag its recorded signers verify for a kit that recorded them" }
# begin install flags
$flags = "--yes"
if ($Light) { $flags += " --light" }
if ($Validator) { $flags += " --validator" } elseif ($Miner) { $flags += " --miner" }
# The kit switches (--judge, --no-judge, --no-auto-update, --payout-lock), relayed as they are to install.sh.
if ($Judge) { $flags += " --judge" }
if ($NoJudge) { $flags += " --no-judge" }
if ($NoAutoUpdate) { $flags += " --no-auto-update" }
if ($PayoutLock) { $flags += " --payout-lock" }
# Checked above: letters and digits only, so it can sit in the command string.
if ($PayoutAddress) { $flags += " --payout-address " + $PayoutAddress }
# install.sh takes the same default (the mainnet once it is declared, a recorded network kept). Any network but the
# testnet is still named to it, whether named here or taken by default; the testnet taken by default is not named,
# so a run stays on the network the clone recorded.
if ($script:NetworkGiven -or $Network -cne "testnet") { $flags += " --network " + $Network }
# Each of these was checked at the top of this file, over its whole value (Test-NetworkOptions).
if ($Model) { $flags += " --model " + $Model }
if ($Owner) { $flags += " --owner " + $Owner }
if ($StakeMax) { $flags += " --stake-max " + $StakeMax }
if ($NoNode) { $flags += " --no-node" }
if ($NoUpnp) { $flags += " --no-upnp" }
if ($NoAutoStake) { $flags += " --no-auto-stake" }
if ($NoGpu) { $flags += " --no-gpu" }
if ($Gpus) {
  $flags += " --gpus " + $Gpus
  if ($Network -ceq "testnet") {
    Warn "-Gpus: one miner identity per card, each with its own stake, faucet drip and 24-word phrase. Under WSL 2 this is not measured on real multi-card hardware: the hourly pinning check (H6 of miner_health.sh) says whether each card held."
  }
}
# end install flags
$CardNotice = @(Get-CardNotice)
$Plan += $CardNotice
if ($Gpus -and $Network -ceq "mainnet") {
  $Plan += "-Gpus $Gpus gives each selected card its own engine, model and signing key. Any stake cap applies to each miner."
  $Plan += "The kit checks each requested GPU UUID in the engine image before starting any miners."
}
if ($DistroState -eq "ready") { $Plan += ("run inside {0}: CONFIG_URL={1} bash {4}/.git/dendra-installer/install.sh {2}  (disk read on {3}:)" -f $Distro, $ConfigUrl, $flags, $DriveLetter, $CloneDir) }
if ($Network -cne "testnet" -and -not $NoNode -and -not $Validator) {
  $router = "; the router is asked over UPnP to forward it to this PC (-NoUpnp skips that)"; if ($NoUpnp) { $router = "" }
  $Plan += "after install.sh, unless it refuses this PC: let other nodes reach the node on TCP $P2PPort (a Windows firewall rule, and unless WSL uses mirrored networking a logon task with administrator rights that forwards the port into WSL$router)"
}
if (-not $NoKeepAlive -and $KeepAliveState -ne "registered") { $Plan += "after install.sh, unless it refuses this PC: register the logon task '$TaskName' (keeps the WSL VM alive while you are logged on)" }
if (-not $NoKeepAlive) {
  Say "  Default startup: After a Windows reboot, the miner waits for your next sign-in. See Windows startup in deploy/README.md for the optional boot task."
}
if ($Driver -eq "missing") {
  if ($Network -ceq "testnet") { Warn "no nvidia-smi.exe on Windows: without the NVIDIA Windows driver the GPU is invisible from WSL, and no mining model runs on the CPU: this PC then joins as a judge on the CPU if the WSL VM has the RAM deploy/hw_probe.sh asks for (MOE_CPU_MIN_RAM_MB), and is refused otherwise. Install the driver from nvidia.com first if this PC has an NVIDIA card." }
  else { Warn "no nvidia-smi.exe on Windows: without the NVIDIA Windows driver the GPU is invisible from WSL, so GPU mining is unavailable. Kit v1.0.1 also requires a usable card for the judge. Kit v1.0.2 can run the judge on the CPU with enough WSL memory. Install the driver from nvidia.com if this PC has an NVIDIA card." }
}
Say ""
Say "== [install] plan =="
foreach ($p in $Plan) { Say "  - $p" }
# The plan alone shows what the memory step would propose, when the distribution can already be asked.
if (-not $Yes -and $NeedsMemory -and $DistroState -eq "ready") { Say ""; Invoke-MemoryStep $false }
if (-not $Yes) {
  Say ""
  Say "  Nothing was done. Re-run with -Yes to apply the plan above."
  Summary "planned"; exit 2
}

# ---------------------------------------------------------------- 3. apply, stopping where a human is needed
function Step([string]$m) { Say ""; Say "== [install] $m ==" }
function Fail([string]$m) {
  Say "  [FAILED] $m"
  Say "  A download or Linux startup may have stopped. Run wsl -l -v and check that $Distro uses version 2. Run the installer again without -Yes to check the plan."
  Summary "failed"; exit 1
}

if ($WslState -eq "missing") {
  Step "installing WSL and $Distro"
  & $Wsl --install -d $Distro --no-launch
  if ($LASTEXITCODE -ne 0) { Fail "wsl --install returned $LASTEXITCODE. If it hangs at 0%, try: wsl --install --web-download -d $Distro" }
  Say ""
  $why = Register-ResumeTask $PSCommandPath
  if ($why) {
    Say "  WSL is installed. Restart Windows now, then run this file again: it continues from here."
    Say "  It will not resume by itself: $why."
  } else {
    Say "  WSL is installed. Restart Windows now. At your next logon a window opens by itself and this installation continues."
    Say "  It is the one-time task '$ResumeTaskName', run as you with administrator rights from a copy of this file that only administrators can change."
    Say ('  To cancel it, in an administrator PowerShell: Unregister-ScheduledTask -TaskName "{0}" -Confirm:$false' -f $ResumeTaskName)
  }
  Summary "restart_required"; exit 0
}
if ($WslState -eq "inbox") {
  Step "updating WSL to the Store build"
  & $Wsl --update
  if ($LASTEXITCODE -ne 0) { Fail "wsl --update returned $LASTEXITCODE. Install 'Windows Subsystem for Linux' from the Microsoft Store, then run this file again." }
  & $Wsl --shutdown
  & $Wsl --version *> $null
  if ($LASTEXITCODE -ne 0) { Fail "WSL still answers as the inbox build after the update. Install it from the Microsoft Store, then run this file again." }
  Say ""
  $WslState = "present"
  $again = Restart-Self $PSCommandPath
  if ($null -ne $again) { exit $again }
  Say "  WSL is now the Store build. Run this file again: it re-reads the distribution with it."
  Summary "rerun_required"; exit 0
}
if ($DistroState -eq "missing") {
  Step "installing $Distro"
  & $Wsl --install -d $Distro --no-launch
  if ($LASTEXITCODE -ne 0) { Fail "wsl --install -d $Distro returned $LASTEXITCODE (try --web-download)" }
  $DistroState = "uninitialized"
}
if ($DistroState -eq "uninitialized") {
  Say ""
  Say "  Open '$Distro' from the Start menu once. It asks for a Linux user name and password - that is the"
  if ($Resume) {
    # A window the task opened has nobody to run it again: it waits for the account, then goes on.
    Say "  account the miner runs under. This window waits for it, up to 30 minutes, and then goes on by itself."
    if (Wait-DistroAccount 1800 15) { $DistroState = "ready" }
  } else {
    Say "  account the miner runs under. Close it when the prompt appears, then run this file again."
  }
  if ($DistroState -ne "ready") {
    if ($Resume) { Say "  No account appeared in 30 minutes. Run this file again once you have opened $Distro." }
    Summary "first_launch_required"; exit 0
  }
}

if ($SystemdState -ne "running") {
  Step "enabling systemd in $Distro"
  $rc = WslSh "root" @'
set -e
if grep -qs '^systemd=true' /etc/wsl.conf; then
  echo unchanged
else
  if grep -qs '^\[boot\]' /etc/wsl.conf; then
    sed -i 's/^\[boot\]/[boot]\nsystemd=true/' /etc/wsl.conf
  else
    printf '\n[boot]\nsystemd=true\n' >> /etc/wsl.conf
  fi
  echo changed
fi
'@
  if ($rc -ne 0) { Fail "could not write /etc/wsl.conf in $Distro" }
  # Whether or not the file changed, systemd was not seen running: the VM is restarted so the setting
  # is read, then the state is asked again through the same sentinel.
  & $Wsl --shutdown
  $s = WslRun @("-d", $Distro, "--exec", "sh", "-c", 'echo sd=$(timeout 120 systemctl is-system-running --wait 2>/dev/null)')
  if (-not ($s -match '(?m)^sd=(running|degraded)\s*$')) { Fail "systemd is still not running in $Distro after the restart (probe answered: '$s')" }
  $SystemdState = "running"
}

# Before anything is installed: install.sh measures the memory the WSL VM has, and refuses a judge below its floor.
if ($Network -cne "testnet" -and $Judge -and -not $Validator) {
  Step "memory of the WSL VM"
  Invoke-MemoryStep $true
}

Step "git and the repository inside $Distro"
$rc = WslSh "root" @'
set -e
if ! command -v git >/dev/null 2>&1 || ! command -v ssh-keygen >/dev/null 2>&1; then
  apt-get update -qq
  apt-get install -y -qq git ca-certificates curl openssh-client
fi
'@
if ($rc -ne 0) { Fail "installing git in $Distro" }
# The marker of the clone this file makes (deploy/install.sh, "A clone made by install.ps1"): this run's token and
# the commit cloned, in the clone's .git, where git never looks. install.sh counts the clone as made for its run only
# while the clone is still as git clone left it, and removes the marker once the clone sits on its release tag. A
# clone that still carries the marker (an earlier run stopped before that) gets the token of this run.
# The installer this file runs is copied with the probe and the pins next to it into the clone's .git
# (dendra-installer), where git never looks: the commit just cloned (main), or, for a clone already there, main
# fetched from $RepoUrl, unless that kit recorded its docker/RELEASE_SIGNERS (DENDRA_RELEASE_SIGNERS_SHA256 in the
# .env of its miner kit or node kit) and the clone still holds that very file: its installer is then taken from the
# newest release tag of $RepoUrl that this file verifies, with the same header check as deploy/install.sh::tag_adopt,
# because main carries no signature and this code runs with sudo. A tag that does not verify stops the run: no
# older tag is taken in its place. A clone without a record has no trust root yet and takes main, as a first
# installation does. Never the clone's own deploy/install.sh: once install.sh has placed the clone on an older
# release (during a governed upgrade, main is ahead of the network), that file is the older release's installer,
# and the installer of v0.2.2 moves a clone already present to main.
$FreshToken = [guid]::NewGuid().ToString("N")
$clone = @'
set -e
d="$HOME/CLONE_DIR"; m="$d/.git/dendra-fresh-clone"; x="$d/.git/dendra-installer"
if [ -d "$d/.git" ]; then
  echo "clone already present: $d"
  s="$d/docker/RELEASE_SIGNERS"; rec=""; have=""
  legacy="$d/deploy/testnet-node"; current="$d/deploy/node-kit"; node="$legacy/.env"
  if { [ -e "$current/.env" ] || [ -L "$current/.env" ]; } &&
     { [ ! -L "$legacy/docker-compose.yml" ] || [ ! -r "$legacy/docker-compose.yml" ]; }; then
    node="$current/.env"
  fi
  for e in "$d/deploy/testnet-miner/.env" "$node" "$HOME/dendra-miner/CHAIN_ID/.env"; do
    [ -e "$e" ] || [ -L "$e" ] || continue
    if [ ! -f "$e" ] || [ ! -r "$e" ] || ! v="$(sed -n 's/^DENDRA_RELEASE_SIGNERS_SHA256=//p' "$e")"; then
      echo "refused: cannot read the kit settings in $e to check the recorded release signers."
      exit 1
    fi
    v="$(printf '%s\n' "$v" | tr -d '\r')"
    if [ -n "$v" ] || grep -q '^DENDRA_RELEASE_SIGNERS_SHA256=' "$e"; then
      if ! printf '%s\n' "$v" | grep -qxE '[0-9a-f]{64}' || [ "${#v}" -ne 64 ]; then
        echo "refused: the recorded release signers in $e are malformed."
        exit 1
      fi
      rec="$rec $v"
    fi
  done
  if [ -n "$rec" ]; then
    if [ ! -f "$s" ] || [ ! -r "$s" ] || ! have="$(sha256sum "$s")"; then
      echo "refused: the clone's docker/RELEASE_SIGNERS cannot be read to verify its recorded signers."
      exit 1
    fi
    have="${have%% *}"
    for v in $rec; do
      if [ "$v" != "$have" ]; then
        echo "refused: docker/RELEASE_SIGNERS of this clone (sha256 $have) is not the file this kit recorded ($v): the trust root changed under the kit, and the installer is not taken from a tag verified with another file. ACCEPT_SIGNERS --accept-new-signers records a new one on purpose. Nothing was changed."
        exit 1
      fi
    done
    if ! command -v ssh-keygen >/dev/null 2>&1; then
      echo "ssh-keygen is not installed, so the signature of the release tag the installer comes from cannot be verified: apt-get install openssh-client, then run this file again. Nothing was changed."
      exit 1
    fi
    ns=refs/dendra-ps1-tags
    t="$(git -C "$d" ls-remote --tags REPO_URL | awk '$2 != "" { print $2 }' | sed -n 's#^refs/tags/##p' | grep -E '^v[0-9]+[.][0-9]+[.][0-9]+$' | sort -rV | head -1)"
    if [ -z "$t" ]; then
      echo "no release tag of REPO_URL could be listed: this kit recorded its signers, so the installer is not taken from main. Nothing was changed."
      exit 1
    fi
    git -C "$d" fetch -q --no-tags REPO_URL "+refs/tags/${t}:${ns}/${t}"
    th="$(git -C "$d" cat-file tag "$ns/$t" 2>/dev/null | awk '$1 == "" { exit } $1 == "tag" { print $2; exit }')"
    ty="$(git -C "$d" cat-file tag "$ns/$t" 2>/dev/null | awk '$1 == "" { exit } $1 == "type" { print $2; exit }')"
    if [ "$th" != "$t" ] || [ "$ty" != commit ]; then
      git -C "$d" update-ref -d "$ns/$t"
      echo "refused: the tag $t that REPO_URL publishes is not a release tag object of that name (its header names ${th:-no tag}, of type ${ty:-unread}): the signed object of another release published under a newer name is not followed. Nothing was changed."
      exit 1
    fi
    if ! git -C "$d" -c gpg.program=/bin/false -c gpg.ssh.allowedSignersFile="$s" verify-tag "$ns/$t" >/dev/null 2>&1; then
      git -C "$d" update-ref -d "$ns/$t"
      echo "refused: the tag $t does not verify with the docker/RELEASE_SIGNERS this kit recorded, and the installer is not taken from main or from an older tag in its place. Nothing was changed."
      exit 1
    fi
    r="$ns/$t"; src="the release tag $t, verified with the signers this kit recorded"
  else
    git -C "$d" fetch -q REPO_URL main
    r=FETCH_HEAD; src="main (this clone has no recorded signers: there is no trust root to verify a tag with)"
  fi
  if [ -f "$m" ]; then
    sed -i 's/^token=.*/token=FRESH_TOKEN/' "$m"
    echo "it carries the marker of a clone this file made: install.sh checks that it is still as git clone left it"
  fi
else
  git clone REPO_URL "$d"
  { echo "token=FRESH_TOKEN"; echo "head=$(git -C "$d" rev-parse HEAD)"; } > "$m"
  r=HEAD; src="main (a first installation)"
fi
rm -rf "$x"; mkdir "$x"
for f in install.sh hw_probe.sh kit_pins.txt; do git -C "$d" show "${r}:deploy/$f" > "$x/$f"; done
echo "installer: deploy/install.sh of $src at $(git -C "$d" rev-parse "$r"), copied to $x"
case "$r" in refs/*) git -C "$d" update-ref -d "$r" ;; esac
'@
$AcceptSigners = "deploy/join.sh"; if ($Network -cne "testnet") { $AcceptSigners = "deploy/mainnet-miner/install.sh" }
$clone = $clone.Replace("REPO_URL", $RepoUrl).Replace("FRESH_TOKEN", $FreshToken).Replace("CLONE_DIR", $CloneDir).Replace("CHAIN_ID", $ChainId).Replace("ACCEPT_SIGNERS", $AcceptSigners)
$rc = WslSh $null $clone
if ($rc -ne 0) { Fail "git clone or git fetch of $RepoUrl in $Distro, or the copy of the installer into the clone's .git (main for a first installation; the newest verified release tag for a kit that recorded its signers)" }

Step "handing over to deploy/install.sh inside $Distro"
Say "  from here on the output is install.sh's, then join.sh's. sudo inside $Distro may ask for your Linux password."
Say ""
# CONFIG_URL and the drive to measure cross into the distribution as environment variables (WSLENV),
# never on the command line: an argument under `--` is read once more by the login shell before
# bash -lc sees it, and a URL with a query string would be split there. The command below carries no
# variable and no quote. The drive is the one read above, so both files judge the same disk.
$env:CONFIG_URL = $ConfigUrl
$env:DENDRA_WSL_HOST_MOUNT = "/mnt/" + $DriveLetter.ToLower()
# The token of the clone's marker crosses the same way; install.sh reads it only against a marker that carries it.
$env:DENDRA_FRESH_CLONE = $FreshToken
$share = "CONFIG_URL/u:DENDRA_WSL_HOST_MOUNT/u:DENDRA_FRESH_CLONE/u"
if ($env:DENDRA_DOCKER_DESKTOP_MOUNT) { $share += ":DENDRA_DOCKER_DESKTOP_MOUNT/u" }
# Read again on every run, the one after a restart included: the networking mode can change between two runs.
$PortForward = Get-PortForwardMode
if ($Network -ceq "mainnet" -and -not $Validator) {
  $env:DENDRA_APP_LAN = Get-AppLan
  $share += ":DENDRA_APP_LAN/u"
}
if ($PortForward) { $env:DENDRA_WINDOWS_PORT_FORWARD = $PortForward; $share = $share + ":DENDRA_WINDOWS_PORT_FORWARD/u" }
if ($PortForward) {
  $env:DENDRA_P2P_PORT = [string]$P2PPort
  $env:DENDRA_WAN_PORT = [string]$RouterPort
  $share += ":DENDRA_P2P_PORT/u:DENDRA_WAN_PORT/u"
  if ($ExternalAddress) { $env:DENDRA_EXTERNAL_ADDRESS = $ExternalAddress; $share += ":DENDRA_EXTERNAL_ADDRESS/u" }
}
if ($env:WSLENV) { $env:WSLENV = $env:WSLENV + ":" + $share } else { $env:WSLENV = $share }
$cmd = "bash $CloneDir/.git/dendra-installer/install.sh " + $flags
$joinedUnmeasured = $false
& $Wsl -d $Distro --cd "~" -- bash -lc $cmd | ForEach-Object {
  if ([string]$_ -match '^DENDRA_INSTALL_SUMMARY .* action=join_unmeasured$') { $joinedUnmeasured = $true }
  $_
}
$rc = $LASTEXITCODE
$applied = $rc -eq 0 -or ($rc -eq 3 -and $joinedUnmeasured)

# The node inside WSL is reached from outside through Windows. Opened for a network other than the testnet, whose node
# the miner's install runs unless -NoNode; never after a refusal, which started nothing.
if ($applied -and $Network -cne "testnet" -and -not $NoNode -and -not $Validator -and (Test-InstalledNode)) {
  Step "letting other nodes reach the node on TCP $P2PPort"
  Open-NodePort
  Write-WanCandidate
} elseif ($applied -and $Network -cne "testnet" -and -not $Validator -and (Test-InstalledNode "off") -and (Test-NodePort)) {
  Close-NodePort
}

# The logon task comes after the role, which install.sh decides (deploy/hw_probe.sh --role): registered earlier,
# it would leave a PC refused there (no usable NVIDIA card and a WSL VM below MOE_CPU_MIN_RAM_MB) with a
# hidden task holding its VM up at every logon for nothing. A refusal (exit 2)
# registers nothing; any other outcome may have left something running in the VM, and the task keeps it alive.
$TaskFailed = ""
if ($rc -ne 2 -and -not $NoKeepAlive) {
  try {
    if ($KeepAliveState -ne "registered") {
      Step "registering the logon task '$TaskName'"
      $action = New-ScheduledTaskAction -Execute (Join-Path $env:SystemRoot "System32/WindowsPowerShell/v1.0/powershell.exe") -Argument (Get-KeepAliveArguments $Distro)
      $trigger = New-ScheduledTaskTrigger -AtLogOn -User (Get-ScheduledTaskUser)
      $principal = New-ScheduledTaskPrincipal -UserId (Get-ScheduledTaskUser) -LogonType Interactive -RunLevel Limited
      $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit (New-TimeSpan -Seconds 0) -MultipleInstances IgnoreNew -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
      $KeepAliveTask = Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Principal $principal -Settings $settings -ErrorAction Stop
      $KeepAliveState = "registered"
    }
    if ($KeepAliveTask.State -eq "Ready") {
      Start-ScheduledTask -TaskName $TaskName -ErrorAction Stop
    } elseif ($KeepAliveTask.State -ne "Running") {
      Warn "The keep-alive task is $($KeepAliveTask.State). Check '$TaskName' in Task Scheduler."
    }
  } catch { $TaskFailed = $_.Exception.Message; Say "  [FAILED] Windows could not set up the keep-alive task. Run Get-ScheduledTask as administrator and check for a conflicting task." }
}
# A task setup failure after a successful install exits 1. Otherwise keep the Linux installer's exit code.
if ($rc -eq 0 -and $TaskFailed) { Summary "failed"; exit 1 }

# Health, from Windows. The hourly check runs inside the distribution and writes its alert file there: nothing on
# the Windows desktop shows it. So the command that reads it, and where the alert lives, are printed here, for
# every outcome that may have left something running (not on a refusal, which started nothing).
$HealthScript = "$CloneDir/deploy/testnet-miner/miner_health.sh"
$HealthAlert = "$CloneDir/deploy/testnet-miner/miner-health.ALERT"
if ($Validator) {
  $HealthScript = "$CloneDir/deploy/validator_health.sh"
  $HealthKit = "node-kit"
  if ($rc -ne 2) {
    $probe = 'd="$HOME/{0}/deploy"; if [ -r "$d/testnet-node/docker-compose.yml" ] && {{ [ -L "$d/testnet-node/docker-compose.yml" ] || [ ! -r "$d/node-kit/docker-compose.yml" ]; }}; then echo testnet-node; fi' -f $CloneDir
    $kit = WslRun @("-d", $Distro, "--exec", "sh", "-c", $probe)
    if ($script:WslRc -eq 0 -and $kit -cmatch "(?m)^testnet-node$") { $HealthKit = "testnet-node" }
  }
  $HealthAlert = "$CloneDir/deploy/$HealthKit/validator-health.ALERT"
}
$HealthLines = @(
  "",
  "  Health, from Windows (the hourly check runs inside $Distro):",
  ("    wsl -d {0} --cd ~ -- bash -lc 'bash {1}'" -f $Distro, $HealthScript),
  ("    its alert file exists only while something is wrong: ~/{0} inside {1}" -f $HealthAlert, $Distro),
  ("    (in File Explorer: \\wsl.localhost\{0}, then your Linux home folder)" -f $Distro)
)
if ($Network -cne "testnet" -and -not $Validator) {
  $HealthLines = @(
    "",
    "  The miner, from Windows (it runs inside $Distro, open its browser app from the Start menu):",
    ("    wsl -d {0} --cd ~ -- bash -lc 'docker compose -p dendra-miner-{1} ps'" -f $Distro, $Network),
    "    Use the app's slot selector to check, start or stop individual miners.",
    ("    Stop all miners: wsl -d {0} --cd ~ -- bash {1}/deploy/mainnet-miner/control.sh stop" -f $Distro, $CloneDir),
    ("    wsl -d {0} --cd ~ -- bash -lc 'docker compose -p dendra-miner-{1} logs --tail 100 miner'" -f $Distro, $Network),
    ("    wsl -d {0} --exec docker exec dendra-miner-{1}-miner-1 dendra-miner status --hourly" -f $Distro, $Network)
  )
}
# Each shortcut reads the current address from the selected distribution when opened.
if ($rc -eq 0 -and -not $Validator -and $Network -ceq "mainnet") {
  Install-AppShortcut
  Open-AppForward $env:DENDRA_APP_LAN
  $HealthLines += "  Open Dendra Miner ($Distro) from the Windows Start menu."
} elseif (-not $Validator -and $Network -ceq "testnet") {
  $HealthLines += ('  powershell -ExecutionPolicy Bypass -File "$(wsl -d {0} --cd ~ --exec wslpath -w {1}/deploy/testnet-app/open_windows.ps1)" -AppPath {1}/deploy/testnet-app/dendra_app.py -Distro {0}' -f $Distro,$CloneDir)
}

if ($rc -ne 0) {
  Say ""
  # install.sh answers with the same three codes as this file; they are passed on, not folded into 1.
  switch ($rc) {
    2 { Say "  install.sh refused (exit 2): read its reason above. The refused step changed nothing, and this run registered no logon task." }
    3 { Say "  install.sh could not measure (exit 3): the host, or the miner's health once join.sh started it (it keeps running and registering). Read the reason above." }
    default { Say "  install.sh exited with ${rc}: a step failed. Windows is prepared; read the output above, then re-run just it:"; Say ("    wsl -d {0} --cd ~ -- bash -lc 'CONFIG_URL={1} DENDRA_WSL_HOST_MOUNT={2} DENDRA_FRESH_CLONE={4} {3}'" -f $Distro, $ConfigUrl, $env:DENDRA_WSL_HOST_MOUNT, $cmd, $FreshToken) }
  }
  if ($rc -eq 2 -and $Network -cne "testnet") {
    Say "  From Windows, install.sh's options are given to this file: -Model, -Owner, -Judge or -NoJudge, -StakeMax,"
    Say "  -NoNode, -NoUpnp, -NoAutoStake, -NoGpu and -Gpus."
  }
  if ($rc -ne 2) { $HealthLines | ForEach-Object { Say $_ } }
  Summary ("linux_side_exit_" + $rc); exit $rc
}
$HealthLines | ForEach-Object { Say $_ }
$CardNotice | ForEach-Object { Say $_ }
Summary "joined"
exit 0
} finally { Exit-SingleRun }
