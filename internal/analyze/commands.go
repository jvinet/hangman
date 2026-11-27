package analyze

import (
	"slices"
	"strings"
)

// wrapper describes a command that runs another command given in its
// arguments: which of its options take a value, and how many positional
// arguments come before the wrapped command.
type wrapper struct {
	valueOpts  map[string]bool
	positional int
	assigns    bool // env: NAME=VALUE arguments come first
}

var wrappers = map[string]wrapper{
	"sudo": {valueOpts: setOf("-u", "-g", "-C", "-D", "-h", "-p", "-r", "-t", "-U", "-T",
		"--user", "--group", "--chdir", "--prompt", "--role", "--type", "--other-user",
		"--host", "--close-from", "--command-timeout")},
	"doas":     {valueOpts: setOf("-u", "-C")},
	"env":      {valueOpts: setOf("-u", "-C", "-S", "--unset", "--chdir", "--split-string"), assigns: true},
	"timeout":  {valueOpts: setOf("-s", "-k", "--signal", "--kill-after"), positional: 1},
	"nice":     {valueOpts: setOf("-n", "--adjustment")},
	"ionice":   {valueOpts: setOf("-c", "-n", "--class", "--classdata")},
	"nohup":    {},
	"setsid":   {},
	"stdbuf":   {valueOpts: setOf("-i", "-o", "-e", "--input", "--output", "--error")},
	"time":     {valueOpts: setOf("-f", "-o", "--format", "--output")},
	"exec":     {valueOpts: setOf("-a")},
	"command":  {},
	"builtin":  {},
	"unbuffer": {},
	"xargs": {valueOpts: setOf("-I", "-n", "-P", "-L", "-l", "-d", "-E", "-e", "-s", "-a",
		"--max-args", "--max-procs", "--delimiter", "--arg-file", "--replace", "--eof",
		"--max-lines", "--max-chars", "--process-slot-var")},
	"watch":  {valueOpts: setOf("-n", "--interval", "-q", "--equexit")},
	"chroot": {valueOpts: setOf("--userspec", "--groups"), positional: 1},
	"flock":  {valueOpts: setOf("-w", "-E", "--timeout", "--conflict-exit-code"), positional: 1},
	"strace": {valueOpts: setOf("-o", "-e", "-p", "-s", "-u")},
}

// innerCommand returns the index in args of the command a wrapper runs, or
// -1 when base is not a wrapper or runs nothing (command -v, a bare xargs).
func innerCommand(base string, args []string) int {
	spec, ok := wrappers[base]
	if !ok {
		return -1
	}
	if base == "command" && (slices.Contains(args, "-v") || slices.Contains(args, "-V")) {
		return -1
	}
	positional := spec.positional
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return indexOrNone(i+1+positional, len(args))
		case len(a) > 1 && strings.HasPrefix(a, "-"):
			if spec.valueOpts[a] {
				i++
			}
		case spec.assigns && strings.Contains(a, "="):
		case positional > 0:
			positional--
		default:
			return i
		}
	}
	return -1
}

func indexOrNone(i, n int) int {
	if i < n {
		return i
	}
	return -1
}

// optionValue returns the value of `--opt VALUE` or `--opt=VALUE`.
func optionValue(args []string, opt string) (string, bool) {
	for i, a := range args {
		if a == opt && i+1 < len(args) {
			return args[i+1], true
		}
		if v, ok := strings.CutPrefix(a, opt+"="); ok && strings.HasPrefix(opt, "--") {
			return v, true
		}
	}
	return "", false
}

var shells = setOf("sh", "bash", "zsh", "dash", "ksh", "mksh", "ash", "fish", "busybox")

func isShell(base string) bool { return shells[base] }

func isPython(base string) bool {
	return base == "python" || strings.HasPrefix(base, "python3") || strings.HasPrefix(base, "python2")
}

var otherInterpreters = setOf("perl", "ruby", "node", "nodejs", "php", "lua", "tclsh",
	"pwsh", "eval", "source", ".", "osascript", "deno", "bun")

// isInterpreter reports whether a command runs code it reads from its
// input or arguments.
func isInterpreter(base string) bool {
	return isShell(base) || isPython(base) || otherInterpreters[base]
}

var downloaders = setOf("curl", "wget", "fetch", "aria2c", "http", "https", "xh", "nc",
	"ncat", "socat")

func isDownloader(base string, args []string) bool {
	if downloaders[base] {
		return true
	}
	// aws s3 cp s3://bucket/key - writes the object to stdout.
	return base == "aws" && len(args) >= 3 && args[0] == "s3" && args[1] == "cp" &&
		args[len(args)-1] == "-"
}

var alwaysDecoders = setOf("gunzip", "zcat", "bunzip2", "bzcat", "unxz", "xzcat", "unzstd",
	"zstdcat", "uudecode", "lz4cat", "unlzma", "lzcat")

func isDecoder(base string, args []string) bool {
	switch {
	case alwaysDecoders[base]:
		return true
	case base == "base64" || base == "base32" || base == "basenc":
		return hasAny(args, "-d", "--decode", "-D")
	case base == "xxd":
		return hasAny(args, "-r", "-revert")
	case base == "openssl":
		return hasAny(args, "-d", "-decrypt")
	case base == "gzip" || base == "bzip2" || base == "xz" || base == "zstd" || base == "lz4":
		return hasAny(args, "-d", "--decompress", "--uncompress")
	}
	return false
}

func isDecoderOrDownloader(base string, args []string) bool {
	return isDecoder(base, args) || isDownloader(base, args)
}

func hasAny(args []string, opts ...string) bool {
	for _, a := range args {
		if slices.Contains(opts, a) {
			return true
		}
	}
	return false
}

// urlClients are the programs whose operands name hosts to connect to.
var urlClients = setOf("curl", "wget", "http", "https", "xh", "xhs", "aria2c", "fetch", "websocat",
	"grpcurl")

// clientValueOpts are, per client, the options whose value is not a host:
// a header, a body, a file, a method. A value read by mistake is only a
// host that no rule names.
var clientValueOpts = map[string]map[string]bool{
	"curl": setOf("-d", "--data", "--data-raw", "--data-binary", "--data-urlencode", "--data-ascii",
		"--json", "-H", "--header", "-F", "--form", "--form-string", "-e", "--referer", "-A",
		"--user-agent", "-o", "--output", "-u", "--user", "-X", "--request", "-b", "--cookie", "-c",
		"--cookie-jar", "-T", "--upload-file", "-w", "--write-out", "-K", "--config", "--cacert",
		"--cert", "--key", "-E", "-m", "--max-time", "--connect-timeout", "--retry", "-r", "--range",
		"-D", "--dump-header", "--trace", "--trace-ascii", "--stderr", "--oauth2-bearer", "-x",
		"--proxy", "-U", "--proxy-user", "-t", "--telnet-option", "--variable"),
	"wget": setOf("-O", "--output-document", "-o", "--output-file", "-a", "--append-output", "-P",
		"--directory-prefix", "--header", "-U", "--user-agent", "--post-data", "--post-file",
		"--body-data", "--body-file", "--method", "-e", "--execute", "-T", "--timeout", "-t",
		"--tries", "-w", "--wait", "--user", "--password", "--http-user", "--http-password",
		"--referer", "--load-cookies", "--save-cookies", "-i", "--input-file", "-Q", "--quota", "-l",
		"--level"),
}

// urlHost returns the host in a URL, or in host[:port][/path] when there
// is no scheme, lowercased. It returns "" when there is no plausible host.
func urlHost(s string) string {
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if j := strings.IndexAny(s, "/?#"); j >= 0 {
		s = s[:j]
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	if at := strings.LastIndexByte(s, '@'); at >= 0 {
		s = s[at+1:]
	}
	if rest, ok := strings.CutPrefix(s, "["); ok { // an IPv6 literal
		h, _, found := strings.Cut(rest, "]")
		if !found {
			return ""
		}
		return strings.ToLower(h)
	}
	if k := strings.IndexByte(s, ':'); k >= 0 {
		s = s[:k]
	}
	s = strings.TrimSuffix(strings.ToLower(s), ".")
	if s == "" || strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789-._") != "" {
		return ""
	}
	return s
}

// shellReadsStdin reports whether a shell given these arguments reads its
// script from stdin: no -c and no script file, or -s.
func shellReadsStdin(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-" || a == "--":
			return i+1 >= len(args)
		case a == "-o" || a == "+o" || a == "-O" || a == "+O" || a == "--rcfile" || a == "--init-file":
			i++
		case strings.HasPrefix(a, "--"):
		case strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+"):
			if strings.Contains(a[1:], "c") {
				return false
			}
			if strings.Contains(a[1:], "s") {
				return true
			}
		default:
			return false // a script file
		}
	}
	return true
}

// pythonReadsStdin reports whether python given these arguments reads its
// script from stdin: no -c, -m or script file, or a script file of -.
func pythonReadsStdin(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-":
			return true
		case a == "-W" || a == "-X" || a == "--check-hash-based-pycs":
			i++
		case strings.HasPrefix(a, "-W") || strings.HasPrefix(a, "-X") || strings.HasPrefix(a, "--"):
		case strings.HasPrefix(a, "-"):
			if strings.ContainsAny(a[1:], "cm") {
				return false
			}
		default:
			return false // a script file
		}
	}
	return true
}
