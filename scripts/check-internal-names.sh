#!/usr/bin/env bash
# check-internal-names.sh - pre-push guard for the public fork.
#
# Scans ONLY the lines added by the commits about to be pushed and exits
# non-zero when any of them contains an internal name. Matches are masked in
# the output so the log itself does not leak the value.
#
# Usage:
#   scripts/check-internal-names.sh [<base>..<head> | <base>]
#
# Default range: @{upstream}..HEAD, else origin/esmith/main..HEAD.
# A line may opt out of the generic patterns with the marker
# `check-internal-names:allow` (does not bypass the private names list).
#
# The private names list (real names, hosts, ids) is NEVER stored in this
# repository. It is read from a local file, one literal per line, `#` comments
# and blank lines ignored, matched case-insensitively:
#   $GOCLAW_INTERNAL_NAMES_FILE  (default: ~/.config/goclaw/internal-names.txt)
# A missing or empty list is an error: the check never passes silently.
#
# Generic patterns built in: non-reserved IPv4, e-mail addresses outside
# example/test domains, /home/<user>/ paths, private key headers.
#
# Exit: 0 clean, 1 hit(s), 2 setup problem (missing list, bad range).

set -euo pipefail

names_file="${GOCLAW_INTERNAL_NAMES_FILE:-$HOME/.config/goclaw/internal-names.txt}"

if [[ ! -r "$names_file" ]]; then
  echo "check-internal-names: private names list not found: $names_file" >&2
  echo "  Create it locally (one literal per line; NEVER commit it) or point" >&2
  echo "  GOCLAW_INTERNAL_NAMES_FILE at it. Refusing to pass without a list." >&2
  exit 2
fi
if ! grep -qvE '^[[:space:]]*(#|$)' "$names_file"; then
  echo "check-internal-names: private names list is empty: $names_file" >&2
  exit 2
fi

range="${1:-}"
if [[ -z "$range" ]]; then
  if git rev-parse --verify -q '@{upstream}' >/dev/null; then
    range='@{upstream}..HEAD'
  elif git rev-parse --verify -q origin/esmith/main >/dev/null; then
    range='origin/esmith/main..HEAD'
  else
    echo "check-internal-names: no range given and no upstream found" >&2
    exit 2
  fi
fi
[[ "$range" == *..* ]] || range="$range..HEAD"

if ! git rev-parse --verify -q "${range%%..*}" >/dev/null; then
  echo "check-internal-names: bad range: $range" >&2
  exit 2
fi

git diff --no-color --no-ext-diff -U0 --diff-filter=AMR "$range" -- . \
  ':(exclude)go.sum' ':(exclude)*.lock' ':(exclude)*pnpm-lock.yaml' |
  NAMES_FILE="$names_file" perl -CSD -e '
use strict; use warnings;
my @names;
open(my $nf, "<:encoding(UTF-8)", $ENV{NAMES_FILE}) or die "cannot read names list\n";
while (my $l = <$nf>) {
  $l =~ s/\r?\n\z//; $l =~ s/^\s+|\s+$//g;
  next if $l eq "" || $l =~ /^#/;
  push @names, lc $l;
}
close $nf;

sub mask {
  my ($s) = @_;
  my $n = length $s;
  return "*" x $n if $n <= 3;
  return substr($s, 0, 1) . ("*" x ($n - 2)) . substr($s, -1);
}

sub reserved_ip {
  my ($a, $b, $c) = @_;
  return 1 if $a == 0 || $a == 10 || $a == 127 || $a >= 224;
  return 1 if $a == 169 && $b == 254;
  return 1 if $a == 172 && $b >= 16 && $b <= 31;
  return 1 if $a == 192 && $b == 168;
  return 1 if $a == 192 && $b == 0 && $c == 2;
  return 1 if $a == 198 && ($b == 18 || $b == 19);
  return 1 if $a == 198 && $b == 51 && $c == 100;
  return 1 if $a == 203 && $b == 0 && $c == 113;
  return 0;
}

my %ok_home = map { $_ => 1 } qw(app user u test testuser sandbox runner dev example foo me you root nonroot);
my ($file, $ln, $hits) = ("", 0, 0);

while (my $line = <STDIN>) {
  chomp $line;
  if ($line =~ m{^\+\+\+ b/(.*)$}) { $file = $1; next; }
  if ($line =~ /^\@\@ -\S+ \+(\d+)/) { $ln = $1 - 1; next; }
  next unless $line =~ /^\+/ && $line !~ /^\+\+\+/;
  $ln++;
  my $t = substr($line, 1);
  my $allow = ($t =~ /check-internal-names:allow/);
  my $lt = lc $t;
  my @found;

  for my $n (@names) {
    push @found, ["private-name", mask($n)] if index($lt, $n) >= 0;
  }
  unless ($allow) {
    while ($t =~ /(?<![\w.])(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})(?![\w.]*\d|-)/g) {
      next if grep { $_ > 255 } ($1, $2, $3, $4);
      next if reserved_ip($1, $2, $3);
      push @found, ["ipv4", mask("$1.$2.$3.$4")];
    }
    while ($t =~ /([A-Za-z0-9._%+-]+)@([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,})/g) {
      my ($u, $d) = ($1, lc $2);
      next if $d =~ /(^|\.)(example\.(com|org|net)|test|localhost|invalid|local|users\.noreply\.github\.com)$/;
      next if $u eq "noreply" || $u eq "git";
      next if $d =~ /^(github\.com|gitlab\.com)$/;
      push @found, ["email", mask("$u\@$d")];
    }
    while ($t =~ m{/(?:home|Users)/([A-Za-z0-9._-]+)/}g) {
      next if $ok_home{$1} || $1 =~ /^</;
      push @found, ["home-path", "/home/" . mask($1) . "/"];
    }
    push @found, ["private-key", "BEGIN ... PRIVATE KEY"]
      if $t =~ /-----BEGIN (?:[A-Z]+ )?PRIVATE KEY-----/;
  }
  for my $f (@found) {
    printf STDERR "%s:%d: [%s] %s\n", $file, $ln, $f->[0], $f->[1];
    $hits++;
  }
}
if ($hits) { print STDERR "check-internal-names: $hits hit(s) in added lines; push blocked.\n"; exit 1; }
print "check-internal-names: clean\n";
'
