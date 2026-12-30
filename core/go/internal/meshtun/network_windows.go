package meshtun

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Journal a random owner tag before Add. A crash between Add and its return
// must be recoverable without claiming any other rule for the same suffix.
const policy = `
$ErrorActionPreference = 'Stop'
$journal = 'HKLM:\SYSTEM\CurrentControlSet\Services\EverNetMeshHelper\Parameters'
$suffix = '.evernet.internal'
$resolver = '100.118.0.2'
$label = 'EverNetMeshHelper'
function Owned($rule, $tag) {
    return ($rule.DisplayName -ceq $label -and $rule.Comment -ceq $tag -and
            @($rule.Namespace).Count -eq 1 -and $rule.Namespace[0] -eq $suffix -and
            (@($rule.NameServers) -join ',') -eq $resolver)
}
function Recover($expected) {
    if (!(Test-Path -LiteralPath $journal)) { return }
    $tag = (Get-ItemProperty -LiteralPath $journal).NrptOwner
    if (!$tag -or ($expected -and $tag -cne $expected)) { return }
    if ($tag -cnotmatch '^EverNetMeshHelper:[0-9a-f]{32}$') { throw 'invalid journal' }
    foreach ($rule in Get-DnsClientNrptRule) {
        if (Owned $rule $tag) {
            Remove-DnsClientNrptRule -Name $rule.Name -Force
        }
    }
    if ((Get-ItemProperty -LiteralPath $journal).NrptOwner -ceq $tag) {
        Remove-ItemProperty -LiteralPath $journal -Name NrptOwner
    }
}
`

const activate = `
if (Get-NetRoute -AddressFamily IPv4 | Where-Object DestinationPrefix -eq '100.118.0.0/16') { throw 'route conflict' }
New-NetIPAddress -InterfaceIndex $index -IPAddress '100.118.0.1' -PrefixLength 16 -PolicyStore ActiveStore | Out-Null
# Duplicate address detection completes asynchronously before the on-link route appears.
for ($attempt = 0; $attempt -lt 40; $attempt++) {
    $route = Get-NetRoute -InterfaceIndex $index -DestinationPrefix '100.118.0.0/16' -PolicyStore ActiveStore -ErrorAction SilentlyContinue
    if ($route) { break }
    Start-Sleep -Milliseconds 100
}
if (!$route) { throw 'missing route' }
[Console]::WriteLine('route')
try {
    foreach ($rule in Get-DnsClientNrptRule) {
        if ($rule.Namespace -contains $suffix) { return }
    }
    $tag = $owner
    if (!(Test-Path -LiteralPath $journal)) { New-Item -Path $journal | Out-Null }
    New-ItemProperty -LiteralPath $journal -Name NrptOwner -Value $tag -PropertyType String -Force | Out-Null
    Add-DnsClientNrptRule -Namespace $suffix -NameServers $resolver -DisplayName $label -Comment $tag
    foreach ($rule in Get-DnsClientNrptRule) {
        if (Owned $rule $tag) {
            foreach ($effective in Get-DnsClientNrptPolicy -Effective) {
                if ($effective.Namespace -contains $suffix -and (@($effective.NameServers) -join ',') -eq $resolver) {
                    [Console]::WriteLine('dns')
                    [void][Console]::ReadLine()
                    Recover $owner
                    return
                }
            }
        }
    }
} catch { }
Recover $owner
[Console]::WriteLine('rollback')
`

// Only a kernel-derived unsigned interface index enters the fixed script.
// ActiveStore and the on-link route follow the lifetime of the Wintun adapter.
func network(ctx context.Context, script string) (*exec.Cmd, error) {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, ErrSetup
	}
	exe := filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.CommandContext(ctx, exe, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Dir = system
	return cmd, nil
}

func cleanup() error { return cleanupLease("") }

func cleanupLease(owner string) error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\EverNetMeshHelper\Parameters`, registry.QUERY_VALUE)
	if err == nil {
		_, _, err = key.GetStringValue("NrptOwner")
		key.Close()
	}
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd, err := network(ctx, policy+"\nRecover '"+owner+"'")
	if err != nil || cmd.Run() != nil {
		return ErrSetup
	}
	return nil
}

// Hold the DNS policy lease over stdin. Closing the helper or its write end
// wakes the same PowerShell process that installed the rule for immediate
// removal. The registry journal also covers loss of both processes.
func (d *device) configureNetwork(index uint32) (bool, error) {
	start := time.Now()
	emit := diagnostics(d.ctx)
	var nonce [16]byte
	rand.Read(nonce[:])
	d.owner = "EverNetMeshHelper:" + hex.EncodeToString(nonce[:])
	script := policy + "\nRecover\n$owner = '" + d.owner + "'\n$index = " + strconv.FormatUint(uint64(index), 10) + "\n" + activate
	ctx, cancel := context.WithCancel(context.Background())
	d.stopNetwork = cancel
	cmd, err := network(ctx, script)
	if err != nil {
		return false, err
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return false, ErrSetup
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return false, ErrSetup
	}
	if err := cmd.Start(); err != nil {
		emit.result("route", start, err)
		return false, ErrSetup
	}
	d.network = cmd
	d.lease = in
	timeout := time.AfterFunc(16*time.Second, cancel)
	defer timeout.Stop()
	stop := context.AfterFunc(d.ctx, cancel)
	defer stop()
	dns, err := networkStatus(out, emit, start)
	if err == nil && !dns {
		d.network = nil
		if err := cmd.Wait(); err != nil {
			emit.result("nrpt_rollback", start, err)
			return false, ErrSetup
		}
	}
	return dns, err
}

// Consume only fixed PowerShell markers. The lease stays open on DNS
// success and EOF alone can signal fallback only after route confirmation.
func networkStatus(out io.Reader, emit reporter, start time.Time) (bool, error) {
	reader := bufio.NewReader(out)
	line, err := reader.ReadSlice('\n')
	if err != nil || string(line) != "route\r\n" {
		emit.result("route", start, ErrSetup)
		return false, ErrSetup
	}
	emit.result("route", start, nil)
	start = time.Now()
	line, err = reader.ReadSlice('\n')
	if err == nil && string(line) == "dns\r\n" {
		emit.result("nrpt", start, nil)
		return true, nil
	}
	emit.result("nrpt", start, ErrSetup)
	if err == io.EOF && len(line) == 0 {
		return false, nil
	}
	if err == nil && string(line) == "rollback\r\n" {
		emit.result("nrpt_rollback", start, nil)
		return false, nil
	}
	return false, ErrSetup
}

func (d *device) releaseNetwork() error {
	start := time.Now()
	emit := diagnostics(d.ctx)
	if d.stopNetwork != nil {
		defer d.stopNetwork()
		if d.network != nil {
			d.lease.Close()
			timeout := time.AfterFunc(5*time.Second, d.stopNetwork)
			defer timeout.Stop()
			if err := d.network.Wait(); err != nil {
				emit.result("nrpt_rollback", start, err)
			}
		}
	}
	if d.owner == "" {
		return nil
	}
	err := cleanupLease(d.owner)
	emit.result("nrpt_rollback", start, err)
	return err
}
