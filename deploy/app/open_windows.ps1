# The mainnet app starts with the kit inside the selected WSL distribution.
param([ValidatePattern('^[A-Za-z0-9._-]+$')][string]$Distro = "Ubuntu")
$ErrorActionPreference = 'Stop'
$lines = @(& wsl.exe -d $Distro --cd '~' --exec ./.local/bin/dendra --local-url)
if ($LASTEXITCODE -ne 0 -or $lines.Count -ne 1) { throw 'The miner app address could not be read.' }
$uri = [Uri]($lines[0].Trim())
$ip = [Net.IPAddress]::Parse($uri.DnsSafeHost)
$b = $ip.GetAddressBytes()
$private = [Net.IPAddress]::IsLoopback($ip) -or
  ($b.Length -eq 4 -and ($b[0] -eq 10 -or ($b[0] -eq 172 -and $b[1] -ge 16 -and $b[1] -le 31) -or ($b[0] -eq 192 -and $b[1] -eq 168))) -or
  ($b.Length -eq 16 -and ($b[0] -band 254) -eq 252)
if (!$private -or $uri.Scheme -ne 'https' -or $uri.Port -ne 47860 -or $uri.UserInfo -or $uri.PathAndQuery -ne '/' -or $uri.Fragment) { throw 'The miner app address is invalid.' }
Start-Process $uri.AbsoluteUri
