package podman

// A foreign FUSE daemon makes no promises about links. Prove what the
// running container actually mounted instead. Never look up the mount or
// any child, even on refusal. The SSH and Podman views must agree on the
// entire filesystem and exact bind; only mount IDs are namespace-local.
const agyForeignBind = `
use Digest::SHA qw(sha256_hex);
use Errno qw(ENOENT);
my (@evidence,%used,$host);
sub contains_path { $_[0] eq "/" || index("$_[1]/","$_[0]/") == 0 }
sub namespace {
 my $ns = readlink("$proc/$_[0]/ns/mnt") or die;
 die unless $ns =~ /^mnt:\[\d+\]$/;
 return $ns;
}
# A single visible chain to the exact mount, no descendants or aliases.
sub exact_mount {
 my ($rows,$point,$root,$dev,$tag) = @_;
 my (%chain,$count);
 for my $f (@$rows) {
  my $path = $f->[4];
  $count++ if $f->[2] eq $dev;
  die if $path ne $point && contains_path($point,$path);
  next unless contains_path($path,$point);
  die if exists $chain{$path} || $f->[3] !~ m!^/!;
  die if $path ne $point && $f->[-3] =~ /^fuse(?:\.|$)/;
  $chain{$path} = $f;
 }
 my $f = $chain{$point} or die;
 die unless $chain{"/"} && $count == 1 && $f->[2] eq $dev && $f->[3] eq $root &&
  $f->[-3] eq "fuse.rclone" && $f->[-2] eq $tag && $f->[5] =~ /^rw(?:,|$)/ && $f->[-1] =~ /^rw(?:,|$)/;
 my $last;
 for my $path (sort keys %chain) {
  my $row = $chain{$path};
  die unless $path eq "/" || $row->[1] eq $last;
  $last = $row->[0];
  push @evidence,@$row;
 }
 return $chain{"/box"};
}
sub foreign_bind {
 my ($c,$m,$src) = @_;
 $host //= mounts("self");
 my @cold = grep { $_->[-3] =~ /^fuse(?:\.|$)/ && contains_path($_->[4],$src) } @$host;
 if (!@cold) {
  # An ordinary bind may be a symlink into a disconnected mount. Reject
  # the link itself before realpath has a chance to follow it.
  if (!$peer && grep { $_->[-3] =~ /^fuse(?:\.|$)/ } @$host) {
   my $path = "";
   for (split m!/!,substr($src,1)) {
    $path .= "/$_";
    unless (lstat($path)) { last if $! == ENOENT; die; }
    die if -l _;
   }
  }
  return "B";
 }
 die unless @cold == 1;
 my ($dev,$point,$tag) = @{$cold[0]}[2,4,-2];
 die unless $point ne "/" && $dev =~ /^0:[1-9]\d*$/ && !$used{$dev}++ && $tag !~ /^dyna-share-/;
 for ($data,$volumes) { die if contains_path($_,$point) || contains_path($point,$_); }
 my ($sub) = $src =~ m!^\Q$point\E(/[^/]+/shared)\z! or die;
 my ($id,$pid) = @$c{qw(ID PID)};
 die unless $id =~ /^[a-f0-9]{64}$/ && $pid =~ /^[1-9]\d*$/ && $c->{Status} eq "running" &&
  $c->{Dyna} eq "" && $c->{Box} eq "" && $c->{Stack} eq "" && $c->{Pod} eq "" && JSON::PP::is_bool($c->{Infra}) && !$c->{Infra} &&
  $c->{Name} !~ /^(?:box_|run_|dyna-)/ && $m->{Destination} eq "/box/shared" && JSON::PP::is_bool($m->{RW}) && $m->{RW};
 my $parent;
 for my $other (@{$c->{Mounts}}) {
  next if $other == $m;
  my $dest = $other->{Destination};
  if ($dest eq "/box" && $other->{Type} eq "volume" && $other->{Name} !~ /^(?:dyna-box-|$)/ && !$parent++) { next; }
  die if contains_path($dest,"/box/shared") || contains_path("/box/shared",$dest);
 }
 die unless $parent;
 my $ns = namespace("self");
 push @evidence,$ns;
 exact_mount($host,$point,"/",$dev,$tag);
 if ($peer) {
  my $group = metadata("$proc/$pid/cgroup");
  my $stat = metadata("$proc/$pid/stat");
  $stat =~ s/^\Q$pid\E \(.*\) //s or die;
  my @fields = split / /,$stat;
  my $mnt = namespace($pid);
  die unless $group =~ m!^0::/[^\n]*/libpod-\Q$id\E\.scope\n\z! && $mnt ne $ns &&
   $fields[0] =~ /^[RSDI]$/ && $fields[19] =~ /^[1-9]\d*$/ && metadata("$proc/$pid/status") =~ /^NSpid:\s+\Q$pid\E\s+1$/m;
  my $boot = metadata("$proc/sys/kernel/random/boot_id");
  die unless $boot =~ /^[a-f0-9-]{36}$/;
  push @evidence,$pid,$fields[19],$group,$mnt,$boot;
  die unless exact_mount(mounts($pid),"/box/shared",$sub,$dev,$tag);
 }
 return "F".sha256_hex(join("\0",$src,$id,$dev,$tag));
}
`
