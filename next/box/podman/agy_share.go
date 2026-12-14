package podman

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/resident-labs/dyna/box"
)

// SetShareApproval selects an engine-local, operator-owned upgrade receipt.
// Like the admission callbacks, it is installed before the first heartbeat.
func (h *Host) SetShareApproval(layout box.Layout) {
	if filepath.IsAbs(layout.Data) {
		h.shareApproval = layout.LegacyShareApproval(h.destination)
	}
}

var shareDigest = regexp.MustCompile(`^[0-9a-f]{64}\n$`)

// Absence and errors never authorize a legacy mount or affect the normal
// service witness. Only the fixed digest may cross to the compute host.
func (h *Host) legacyShareApproval() string {
	if h.shareApproval == "" {
		return ""
	}
	f, err := os.OpenFile(h.shareApproval, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode() != 0600 || info.Size() != 65 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(f, 66))
	if err != nil || !shareDigest.Match(b) {
		return ""
	}
	return string(b[:64])
}

// Use only the same projected rows that go to checkAgyMounts. The inspected
// container set is unchanged, so the existing Go ownership and generation
// checks still apply. S marks a managed share; F needs the live foreign
// mount proof in both views; B needs ordinary realpath.
const agyBindSources = `
use strict;
use warnings FATAL => "all";
use JSON::PP qw(decode_json);
my ($mount,$length,$data,$volumes,$peer) = @ARGV;
` + agyMountInfo + agyForeignBind + `
my $id = qr/[0-7][0-9A-HJKMNP-TV-Z]{25}/;
my %sources;
while (<STDIN>) {
 $length -= length;
 my $c = decode_json($_);
 my $shared;
 for my $m (@{$c->{Mounts}}) {
  next unless $m->{Type} eq "bind";
  my $src = $m->{Source};
  die if $src =~ /[\p{Cc}\x{fffd}]/;
  utf8::encode($src);
  die unless $src =~ m!^/! && $src !~ m!//|/\.{1,2}(?:/|$)|/$!;
  my $kind;
  die if index("$mount/","$src/") == 0;
  if (index($src,"$mount/") == 0) {
   die unless $src =~ m!^\Q$mount\E/room_$id/shared\z! && !$shared;
   $shared = $m;
   die unless $m->{Destination} eq "/box/shared" && JSON::PP::is_bool($m->{RW}) && $m->{RW};
   $kind = "S";
  } else {
   $kind = foreign_bind($c,$m,$src);
  }
  $sources{$src} = $kind;
 }
 next unless $shared;
 my $box = $c->{Box};
 die unless $box ne "" || ($c->{Name} =~ /^run_$id\z/ && $c->{Stack} eq "" && !$c->{Infra} && $c->{Pod} eq "");
 for my $m (@{$c->{Mounts}}) {
  my $dest = $m->{Destination};
  next if $dest eq "/box" && $box ne "" && $m->{Type} eq "volume" && $m->{Name} eq "dyna-box-$box";
  next if $m == $shared;
  die if $dest eq "/" || $dest eq "/box" || $dest =~ m!^/box/shared(?:/|$)!;
 }
}
die unless $length == -1;
if (@evidence) {
 for my $point (map { $_->[4] } grep { $used{$_->[2]} } @$host) {
  for (keys %sources) { die if contains_path($_,$point); }
 }
 print "cold:",sha256_hex(join("\0",@evidence)),"\n";
}
for (sort keys %sources) { print "$sources{$_}$_\n"; }
print "complete\n";
`

// Both bind checks read bounded proc metadata, including the same strict
// mountinfo escaping and ID checks. No paths in the table are opened.
const agyMountInfo = `
my $proc = "/proc";
sub metadata {
 open my $f,"<",$_[0] or die;
 my $n = read($f,my $s,8*1024*1024);
 die unless $n && eof($f) && substr($s,-1) eq ($_[1] // "\n");
 return $s;
}
sub mounts {
 my ($pid) = @_;
 my (@rows,%ids);
 for (split /\n/,metadata("$proc/$pid/mountinfo")) {
  my @f = split / /;
  die unless @f >= 10 && $f[-4] eq "-" && $f[0] =~ /^[1-9]\d*$/ && !$ids{$f[0]}++ &&
   $f[1] =~ /^\d+$/ && $f[2] =~ /^\d+:\d+$/ && length $f[3] && $f[4] =~ m!^/!;
  for (@f[3,4]) {
   die if /\\(?!040|011|012|134)/;
   s/\\(040|011|012|134)/chr(oct($1))/ge;
  }
  push @rows,\@f;
 }
 return \@rows;
}
`

// The same check runs in the SSH and Podman namespaces. A namespace copy
// can have its own mount IDs, but must expose the same whole superblock.
// The SSH view must also match the live service and its non-recycled ID.
// Never open a path beneath the mount. Only fixed failure stages leave the
// host; the observations compared across both inspections stay in the shell.
const agyShareView = `
use strict;
use warnings FATAL => "all";
use Config;
use Fcntl qw(O_NOFOLLOW O_DIRECTORY);
use Errno qw(ENOENT);
my ($mount,$owner,$peer,$approval,$binary,$socket,$cache) = @ARGV;
(my $parent_dir = $mount) =~ s!/[^/]+$!!;
` + agyMountInfo + `
sub view {
 my ($pid) = @_;
 my (%devices,%chain,$devno,$tag);
 for my $row (@{mounts($pid)}) {
  my @f = @$row;
  my ($id,$parent,$dev,$root,$path,$opts) = @f;
  $devices{$dev}++;
  die if $path eq $parent_dir || index($path,"$mount/") == 0;
  next unless $path eq "/" || index("$mount/","$path/") == 0;
  # An unrelated nsfs root can be net:[12345], not a pathname.
  die if $root !~ m!^/! || exists $chain{$path};
  $chain{$path} = [$id,$parent];
  if ($path ne $mount) {
   die if $f[-3] =~ /^fuse(?:\.|$)/;
   next;
  }
  die unless $root eq "/" && $f[-3] eq "fuse.rclone" && $f[-2] =~ /^(?:dyna-share-v1-[a-f0-9]{32}|share:)$/ &&
   $opts =~ /^rw(?:,|$)/ && $f[-1] =~ /^rw(?:,|$)/;
  # Check ownership in the host and service views. The Podman copy
  # must match their very same device and tag, not an assumed mapped UID.
  die if defined $peer && $f[-1] !~ /(?:^|,)user_id=\Q$owner\E(?:,|$)/;
  ($devno,$tag) = ($dev,$f[-2]);
 }
 my $last;
 for my $path (sort keys %chain) {
  my ($id,$parent) = @{$chain{$path}};
  die unless $path eq "/" || $parent eq $last;
  $last = $id;
 }
 die unless defined $last;
 return ("local", $last) unless defined $devno;
 die unless $devices{$devno} == 1;
 return ("$devno:$tag",$last);
}
my ($fs,$id) = view("self");
# Pin every component in turn. O_PATH does not list the directory or open
# its contents. fdinfo ties the final descriptor to the parsed mount row.
my $fd;
my $prefix = "";
for (split m!/!,substr($mount,1)) {
 my $next;
 unless (sysopen($next,"$prefix/$_",010000000 | O_NOFOLLOW | O_DIRECTORY)) {
  last if $fs eq "local" && $! == ENOENT;
  die;
 }
 $fd = $next;
 $prefix = "/proc/self/fd/".fileno($fd);
}
my $info = metadata("/proc/self/fdinfo/".fileno($fd));
die unless $info =~ /^mnt_id:\s+\Q$id\E$/m;
if ($fs eq "local") {
 die if defined $peer && $peer ne "local";
 print "local\n";
 exit;
}
# Linux statx(AT_EMPTY_PATH|AT_NO_AUTOMOUNT|AT_STATX_DONT_SYNC,
# STATX_MNT_ID_UNIQUE). Do not depend on optional Perl syscall headers.
my ($arch) = $Config{archname} =~ /^(x86_64|aarch64)-linux/;
my $nr = {x86_64=>332,aarch64=>291}->{$arch};
die unless $Config{ptrsize} == 8 && $Config{ivsize} == 8;
my $buf = "\0" x 256;
my $empty = "";
die if syscall($nr,fileno($fd),$empty,0x5800,0x4000,$buf) || !(unpack("L",$buf) & 0x4000);
my $unique = unpack("Q",substr($buf,144,8));
my $ns = readlink("$proc/self/ns/mnt") or die;
die unless $unique && $ns =~ /^mnt:\[\d+\]$/;
my $sample = "$fs $id $unique $ns";
if (!defined $peer) { print "$sample\n"; exit; }
die unless $peer =~ /^\Q$fs\E \d+ \d+ mnt:\[\d+\]\z/;
my $unit = "dyna-share.service";
my @keys = qw(Id ActiveState SubState NotifyAccess MainPID ControlGroup InvocationID StatusText);
open my $show,"-|","systemctl","--user","show","--all","--no-pager","--property=".join(",",@keys),$unit or die;
my $size = read($show,my $props,4096);
die unless $size && eof($show) && close($show) && $props =~ /\n\z/;
my %s;
for (split /\n/,$props) {
 die unless /^([A-Za-z]+)=([^\r\n]*)$/ && !exists $s{$1};
 $s{$1} = $2;
}
die unless keys(%s) == @keys;
my ($pid,$inv,$group) = @s{qw(MainPID InvocationID ControlGroup)};
die unless $s{Id} eq $unit && $s{ActiveState} eq "active" && $s{SubState} eq "running" &&
 $pid =~ /^[1-9]\d*$/ && $inv =~ /^[a-f0-9]{32}$/ && $group =~ m!^/.*/\Q$unit\E$!;
die unless metadata("$proc/$pid/status") =~ /^Uid:\s+$owner\s+$owner\s+$owner\s+$owner$/m &&
 metadata("$proc/$pid/cgroup") eq "0::$group\n" && readlink("$proc/$pid/ns/mnt") eq $ns;
my ($daemon,$mid) = view($pid);
die unless $daemon eq $fs && $mid eq $id;
my $boot = metadata("$proc/sys/kernel/random/boot_id");
die unless $boot =~ /^[a-f0-9-]{36}$/;
if ($fs =~ /:share:$/) {
 # Upgrade only: no receipt, no fallback. The operator approved this exact
 # boot, unit invocation, non-recycling mount ID and reviewed executable.
 my ($minor) = $fs =~ /^0:([1-9]\d*):share:$/ or die;
 die unless length($approval) && $s{NotifyAccess} eq "none" && $s{StatusText} eq "";
 require Digest::SHA;
 my $exe = Digest::SHA->new(256)->addfile("$proc/$pid/exe")->hexdigest;
 chomp(my $boot_id = $boot);
 die unless Digest::SHA::sha256_hex("dyna-share-legacy-v1:$boot_id:$inv:$unique:$exe") eq $approval;
 my $argv = join("\0",$binary,"share","mount","--server",$socket,"--dir",$mount,"--cache",$cache,"");
 die unless metadata("$proc/$pid/cmdline","\0") eq $argv;
 # The approved releases set VFS links only via RCLONE_VFS_LINKS or
 # RCLONE_LINKS. Check initial names in place, never export values.
 die if metadata("$proc/$pid/environ","\0") =~ /(?:\A|\0)(?:RCLONE_|LD_|GLIBC_TUNABLES=)/;
 # Linux fuse_dev_show_fdinfo reports fc->dev == sb->s_dev. For a
 # major-zero FUSE filesystem this is exactly the mountinfo minor.
 opendir my $fds,"$proc/$pid/fd" or die;
 my @fuse = grep { /^\d+$/ && readlink("$proc/$pid/fd/$_") eq "/dev/fuse" } readdir $fds;
 die unless @fuse == 1;
 my @connections = metadata("$proc/$pid/fdinfo/$fuse[0]") =~ /^fuse_connection:([^\n]*)$/mg;
 die unless @connections == 1 && $connections[0] =~ /^[ \t]+\Q$minor\E$/;
 $sample .= " $fuse[0]";
} else {
 my $device = (split /:/,$fs)[2];
 die unless $s{NotifyAccess} eq "main" && $s{StatusText} eq "dyna-share-v1:$inv:$unique:$device";
}
my $stat = metadata("$proc/$pid/stat");
$stat =~ s/^\Q$pid\E \(.*\) //s or die;
my @fields = split / /,$stat;
die unless $fields[0] =~ /^[RSDI]$/ && $fields[19] =~ /^[1-9]\d*$/;
print "$sample $peer $inv $pid $fields[19] $group $boot";
`
