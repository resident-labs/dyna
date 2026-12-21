package podman

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/provider"
)

// ProviderSpec is built from the supervisor's successful detached run, never
// from Podman inspect.
type ProviderSpec struct {
	ID, Name, ActivationLabel string
	ReadOnlyBinds             map[string]string // exact destination -> source
	Scratch                   string            // only writable bind, always at provider.ScratchDir
}

// ProviderProof can be compared but cannot be reconstructed from a provider
// label, boot receipt or image. No account path or process data leaves the host.
type ProviderProof struct{ id, launch, observation string }

// ProviderTmpfsOptions is the exact /tmp contract at launch and inspection.
// Podman 5.7 adds rprivate and tmpcopyup if omitted; name both explicitly.
const (
	providerTmpfsStart      = "rw,nosuid,nodev,size="
	providerTmpfsEnd        = ",mode=1777,rprivate,tmpcopyup"
	ProviderTmpfsOptions    = providerTmpfsStart + "1g" + providerTmpfsEnd
	PiGTmpfsOptions         = providerTmpfsStart + "512m" + providerTmpfsEnd
	WorkerSmokeTmpfsOptions = providerTmpfsStart + "256m" + providerTmpfsEnd
)

var errProviderProof = errors.New("could not verify the isolated provider runtime")

// ErrProviderQuery means the collector could not obtain a Podman sample.
// Unlike a rejected sample, a failed query can be repeated.
const ErrProviderQuery = captureFailure("podman-query")

type captureFailure string

func (e captureFailure) Error() string { return string(e) }
func (e captureFailure) Unwrap() error { return errProviderProof }

// CaptureProvider takes one local sample. Only the supervisor can bind two
// matching samples to its own successful, freshly launched boot. Errors are
// fixed codes only: never include a path, observed field or subprocess output.
func CaptureProvider(ctx context.Context, spec ProviderSpec) (ProviderProof, error) {
	expected := []string{"/opt/dyna/runtime", box.AgyBinary, provider.TokenPath, provider.EgressDir}
	if _, vibe := spec.ReadOnlyBinds[box.VibeDir]; vibe {
		expected = []string{"/opt/dyna/runtime", box.VibeDir, provider.VibeEnv, provider.VibeAuth, provider.EgressDir}
	}
	if !providerHex(spec.ID) || !providerHex(spec.ActivationLabel) || spec.Name == "" || len(spec.ReadOnlyBinds) != len(expected) {
		return ProviderProof{}, captureFailure("launch-spec")
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00%s\x00%s\x00", spec.ID, spec.Name, spec.ActivationLabel)
	expected = append(expected, provider.ScratchDir)
	slices.Sort(expected)
	for _, dest := range expected {
		src := spec.ReadOnlyBinds[dest]
		if dest == provider.ScratchDir {
			src = spec.Scratch
		}
		if !filepath.IsAbs(src) || filepath.Clean(src) != src || strings.ContainsAny(src, "\x00\n\r") {
			return ProviderProof{}, captureFailure("launch-spec")
		}
		fmt.Fprintf(hash, "%s\x00%s\x00", dest, src)
	}
	launch := hex.EncodeToString(hash.Sum(nil))
	cmd := exec.CommandContext(ctx, "perl", "-e", providerObservation, "--", spec.ID, launch)
	cmd.WaitDelay = 2 * time.Second // a Podman child may outlive the collector and retain stderr
	out, err := cmd.Output()
	if err != nil {
		reason := "collector"
		var exit *exec.ExitError
		// Prefer a completed proof refusal even if the deadline raced its exit.
		if errors.As(err, &exit) && exit.ExitCode() >= 0 {
			if exit.ExitCode() == 60 {
				return ProviderProof{}, ErrProviderQuery
			}
			if stage := observationStage[exit.ExitCode()]; stage != "" {
				reason = stage
			}
		} else if ctx.Err() == context.DeadlineExceeded {
			return ProviderProof{}, ErrProviderQuery
		} else if ctx.Err() != nil {
			reason = "interrupted"
		}
		return ProviderProof{}, captureFailure(reason)
	}
	observed, ok := strings.CutSuffix(string(out), "\n")
	if !ok || !providerHex(observed) {
		return ProviderProof{}, captureFailure("digest")
	}
	return ProviderProof{id: spec.ID, launch: launch, observation: observed}, nil
}

func providerHex(value string) bool {
	b, err := hex.DecodeString(value)
	return err == nil && len(b) == sha256.Size && strings.ToLower(value) == value
}

// Only known exit codes become diagnostic labels.
var observationStage = map[int]string{
	40: "machine-boot",
	41: "store-info",
	42: "store-identity",
	43: "inspect",
	44: "container-state",
	45: "isolation",
	46: "tmpfs-count",
	47: "tmpfs-options",
	48: "mount-type",
	49: "mount-contract",
	50: "init-pid",
	51: "init-process",
	52: "init-status",
	53: "init-cgroup",
	54: "namespaces",
	55: "executable-path",
	56: "init-executable",
	57: "scratch-mount",
	59: "init-drift",
}

// Compare the exact launch mounts and isolated init process without reading
// credentials or inspecting unrelated processes. Only a digest goes to stdout.
const providerObservation = `
use strict;
use warnings FATAL => 'all';
use Cwd qw(abs_path);
use Digest::SHA qw(sha256_hex);
use JSON::PP qw(decode_json);
my ($id, $expected) = @ARGV;
my $proc = '/proc';
sub read_metadata {
 open my $f, '<', $_[0] or die;
 local $/;
 my $s = <$f>;
 close $f or die;
 die unless defined $s && length $s;
 return $s;
}
my $stage = 40;
sub command {
 open my $f, '-|', @_ or die;
 local $/;
 my $s = <$f>;
 # Distinguish a failed child from invalid data returned on success.
 unless (close $f) { $stage = 60; die; }
 return $s;
}
sub inode {
 my @s = stat($_[0]) or die;
 return "$s[0]:$s[1]";
}
sub canonical {
 my ($path) = @_;
 die unless $path =~ m!^/! && abs_path($path) eq $path;
 return inode($path);
}
sub ns {
 my ($pid,$kind) = @_;
 my $n = readlink("$proc/$pid/ns/$kind") or die;
 die unless $n =~ /^\Q$kind\E:\[\d+\]$/;
 return $n;
}
sub process {
 my ($pid) = @_;
 my $stat = read_metadata("$proc/$pid/stat");
 $stat =~ s/^\Q$pid\E \(.*\) //s or die;
 my @fields = split ' ', $stat;
 die unless $fields[0] =~ /^[RSDI]$/ && $fields[1] =~ /^\d+$/ && $fields[19] =~ /^[1-9]\d*$/;
 return [$pid, $fields[1], $fields[19], inode("$proc/$pid/exe"), ns($pid,'pid'),read_metadata("$proc/$pid/cgroup")];
}
END { $? = $stage if $? && defined $stage; }
my $machine = read_metadata('/etc/machine-id');
my $boot = read_metadata("$proc/sys/kernel/random/boot_id");
die unless $machine =~ /^[0-9a-f]{32}$/ && $boot =~ /^[0-9a-f-]{36}$/;
$stage = 41;
my ($graph,$volumes) = @{decode_json(command('podman','info','--format','[{{json .Store.GraphRoot}},{{json .Store.VolumePath}}]'))};
$stage = 42;
my @evidence = ($machine,$boot,$>,ns('self','pid'),canonical($graph),canonical($volumes));
my $format = '{"id":{{json .ID}},"name":{{json .Name}},"label":{{json (index .Config.Labels "dyna.provider.activation")}},"status":{{json .State.Status}},"pid":{{.State.Pid}},"pod":{{json .Pod}},"restart":{{json .HostConfig.RestartPolicy.Name}},"isolation":"{{.State.Running}}:{{.State.Paused}}:{{.State.Restarting}}:{{.IsInfra}}:{{.HostConfig.ReadonlyRootfs}}:{{.HostConfig.Privileged}}:{{.HostConfig.NetworkMode}}:{{len .HostConfig.Devices}}","tmpfs":{{json .HostConfig.Tmpfs}},"mounts":[{{range $i,$m := .Mounts}}{{if $i}},{{end}}[{{json .Type}},{{json .Source}},{{json .Destination}},{{.RW}}]{{end}}]}';
$stage = 43;
my $meta = decode_json(command('podman','container','inspect','--format',$format,'--',$id));
$stage = 44;
die unless $meta->{id} eq $id && $meta->{status} eq 'running' && $meta->{pod} eq '' && $meta->{restart} =~ /^(no|none)?$/;
$stage = 45;
die unless $meta->{isolation} eq 'true:false:false:false:true:false:none:0';
$stage = 46;
my $tmp = $meta->{tmpfs};
die unless keys(%$tmp)==1;
$stage = 47;
die unless $tmp->{'/tmp'} eq '` + ProviderTmpfsOptions + `';
$stage = 48;
my $scratch = '` + provider.ScratchDir + `';
my %bind;
for (@{$meta->{mounts}}) {
 my ($kind,$src,$dest,$rw) = @$_;
 die unless $kind eq 'bind' && JSON::PP::is_bool($rw) && !exists $bind{$dest};
 die unless $dest eq $scratch ? $rw : !$rw;
 $bind{$dest} = $src;
}
$stage = 49;
my @contract = ($id,$meta->{name},$meta->{label});
for my $dest (sort keys %bind) {
 push @contract, $dest,$bind{$dest};
}
die unless sha256_hex(join("\0",@contract,'')) eq $expected;
$stage = 50;
my $init = $meta->{pid};
die unless $init =~ /^[1-9]\d*$/;
$stage = 51;
my $leader = process($init);
$stage = 52;
my $status = read_metadata("$proc/$init/status");
die unless $status =~ /^NoNewPrivs:\s+1$/m && $status =~ /^CapEff:\s+0+$/m && $status =~ /^NSpid:\s+\Q$init\E\s+1$/m;
$stage = 53;
die unless $leader->[5] =~ m!^0::/[^\n]*/libpod-\Q$id\E\.scope$!;
$stage = 54;
for my $kind (qw(pid net mnt ipc uts cgroup user)) {
 my $value = ns($init,$kind);
 die if $value eq ns('self',$kind);
 push @evidence, $value;
}
$stage = 57;
my $storage = canonical($bind{$scratch});
die unless inode("$proc/$init/root$scratch") eq $storage;
push @evidence, $storage;
$stage = 55;
my $runtime = canonical($bind{'/opt/dyna/runtime'});
my $program = canonical($bind{'` + box.VibeDir + `'} // $bind{'` + box.AgyBinary + `'});
$stage = 56;
die unless $leader->[3] eq $runtime;
push @evidence, @$leader, $program, $expected;
$stage = 59;
die unless join("\0",@$leader) eq join("\0",@{process($init)});
print sha256_hex(join("\0",@evidence)),"\n";
`
