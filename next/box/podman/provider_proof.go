package podman

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/provider"
)

// ProviderSpec is built from the supervisor's successful detached run, never
// from a subsequent lookup. It stays inside the engine process.
type ProviderSpec struct {
	ID, Name, ActivationLabel string
	ReadOnlyBinds             map[string]string // exact destination -> source
}

// ProviderProof can be compared but cannot be reconstructed from a provider
// label, boot receipt or image. No account path or process data leaves the host.
type ProviderProof struct{ id, launch, observation string }

var errProviderProof = errors.New("could not verify the isolated provider runtime")

// CaptureProvider takes one local sample. Only the supervisor can bind two
// matching samples to its own successful, freshly launched boot.
func CaptureProvider(ctx context.Context, spec ProviderSpec) (ProviderProof, error) {
	if !providerHex(spec.ID) || !providerHex(spec.ActivationLabel) || spec.Name == "" || len(spec.ReadOnlyBinds) != 4 {
		return ProviderProof{}, errProviderProof
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00%s\x00%s\x00", spec.ID, spec.Name, spec.ActivationLabel)
	for _, dest := range slices.Sorted(maps.Keys(spec.ReadOnlyBinds)) {
		switch dest {
		case "/opt/dyna/runtime", box.AgyBinary, provider.TokenPath, provider.EgressDir:
		default:
			return ProviderProof{}, errProviderProof
		}
		src := spec.ReadOnlyBinds[dest]
		if !filepath.IsAbs(src) || filepath.Clean(src) != src || strings.ContainsAny(src, "\x00\n\r") {
			return ProviderProof{}, errProviderProof
		}
		fmt.Fprintf(hash, "%s\x00%s\x00", dest, src)
	}
	launch := hex.EncodeToString(hash.Sum(nil))
	out, err := exec.CommandContext(ctx, "perl", "-e", providerObservation, "--", spec.ID, launch).Output()
	observed, ok := strings.CutSuffix(string(out), "\n")
	if err != nil || !ok || !providerHex(observed) {
		return ProviderProof{}, errProviderProof
	}
	return ProviderProof{id: spec.ID, launch: launch, observation: observed}, nil
}

func providerHex(value string) bool {
	b, err := hex.DecodeString(value)
	return err == nil && len(b) == sha256.Size && strings.ToLower(value) == value
}

// The same fixed, metadata-only observation runs on the engine at launch and
// on the exact registered master at reproof. Do not give a remote machine the
// launch spec, read credentials, inspect the full environment or run an exec.
// Only a digest goes to stdout; any partial, missing or changed subject fails.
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
sub command {
 open my $f, '-|', @_ or die;
 local $/;
 my $s = <$f>;
 close $f or die;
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
my $machine = read_metadata('/etc/machine-id');
my $boot = read_metadata("$proc/sys/kernel/random/boot_id");
die unless $machine =~ /^[0-9a-f]{32}$/ && $boot =~ /^[0-9a-f-]{36}$/;
my ($graph,$volumes) = @{decode_json(command('podman','info','--format','[{{json .Store.GraphRoot}},{{json .Store.VolumePath}}]'))};
my @evidence = ($machine,$boot,$>,ns('self','pid'),canonical($graph),canonical($volumes));
my $format = '{"id":{{json .ID}},"name":{{json .Name}},"label":{{json (index .Config.Labels "dyna.provider.activation")}},"status":{{json .State.Status}},"pid":{{.State.Pid}},"pod":{{json .Pod}},"restart":{{json .HostConfig.RestartPolicy.Name}},"isolation":"{{.State.Running}}:{{.State.Paused}}:{{.State.Restarting}}:{{.IsInfra}}:{{.HostConfig.ReadonlyRootfs}}:{{.HostConfig.Privileged}}:{{.HostConfig.NetworkMode}}:{{len .HostConfig.Devices}}","tmpfs":{{json .HostConfig.Tmpfs}},"mounts":[{{range $i,$m := .Mounts}}{{if $i}},{{end}}[{{json .Type}},{{json .Source}},{{json .Destination}},{{.RW}}]{{end}}]}';
my $meta = decode_json(command('podman','container','inspect','--format',$format,'--',$id));
die unless $meta->{id} eq $id && $meta->{status} eq 'running' && $meta->{pod} eq '' && $meta->{restart} =~ /^(no|none)?$/;
die unless $meta->{isolation} eq 'true:false:false:false:true:false:none:0';
my $tmp = $meta->{tmpfs};
die unless keys(%$tmp)==1 && $tmp->{'/tmp'} eq 'rw,nosuid,nodev,size=1g,mode=1777';
my %bind;
for (@{$meta->{mounts}}) {
 my ($kind,$src,$dest,$rw) = @$_;
 die unless $kind eq 'bind' && JSON::PP::is_bool($rw) && !$rw && !exists $bind{$dest};
 $bind{$dest} = $src;
}
my @contract = ($id,$meta->{name},$meta->{label});
for my $dest (sort keys %bind) {
 push @contract, $dest,$bind{$dest};
}
die unless sha256_hex(join("\0",@contract,'')) eq $expected;
my $init = $meta->{pid};
die unless $init =~ /^[1-9]\d*$/;
my $leader = process($init);
my $status = read_metadata("$proc/$init/status");
die unless $status =~ /^NoNewPrivs:\s+1$/m && $status =~ /^CapEff:\s+0+$/m && $status =~ /^NSpid:\s+\Q$init\E\s+1$/m;
die unless $leader->[5] =~ m!^0::/[^\n]*/libpod-\Q$id\E\.scope$!;
for my $kind (qw(pid net mnt ipc uts cgroup user)) {
 my $value = ns($init,$kind);
 die if $value eq ns('self',$kind);
 push @evidence, $value;
}
my $runtime = canonical($bind{'/opt/dyna/runtime'});
my $program = canonical($bind{'/opt/agy/antigravity'});
die unless $leader->[3] eq $runtime;
push @evidence, @$leader, $program, $expected;
sub owned {
 my ($pid) = @_;
 my @path;
 my %seen;
 while ($pid != $init) {
  die if $pid < 2 || $seen{$pid}++;
  my $p = process($pid);
  die unless $p->[4] eq $leader->[4] && $p->[5] eq $leader->[5] && $p->[2] >= $leader->[2];
  die if !@path && $p->[3] ne $program;
  push @path, @$p;
  $pid=$p->[1];
 }
 die unless @path;
 return join("\0",@path);
}
sub processes {
 open my $f, '-|','pgrep','-f','^/opt/agy/antigravity([[:space:]]|$)' or die;
 my @pids = <$f>;
 if (!close $f) { die unless $? == 256 && !@pids; }
 my @paths;
 for (@pids) { chomp; die unless /^[1-9]\d*$/; push @paths,owned($_); }
 return join("\0",@paths);
}
my $first = processes();
die unless $first eq processes() && join("\0",@$leader) eq join("\0",@{process($init)});
print sha256_hex(join("\0",@evidence)),"\n";
`
