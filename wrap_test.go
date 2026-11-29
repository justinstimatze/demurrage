package main

import "testing"

func TestRedactCmd(t *testing.T) {
	cases := map[string]string{
		"API_TOKEN=abc123 ./hook run":         "API_TOKEN=<redacted> ./hook run",
		"A=1 B=two python3 /x/y.py stop":      "A=<redacted> B=<redacted> python3 /x/y.py stop",
		"/bin/hook --flag value":              "/bin/hook --flag value",
		"bash -c 'X=secret cmd' # trailing":   "bash -c 'X=<redacted> cmd' # trailing",
		"cmd --url=https://example.com/a?b=c": "cmd --url=https://example.com/a?b=c",
	}
	for in, want := range cases {
		if got := redactCmd(in); got != want {
			t.Errorf("redactCmd(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestShellQuoteRoundTrip(t *testing.T) {
	for _, c := range []string{"plain", "with space", "it's quoted", `a "b" $c`, "x\ny"} {
		got, ok := shUnquote(shQuote(c))
		if !ok || got != c {
			t.Errorf("round trip of %q gave %q, ok=%v", c, got, ok)
		}
	}
}

func TestHookKeyUnwrapsInstalled(t *testing.T) {
	plain := hookKey("Stop", "python3 /a/slow_hook.py stop")
	wrapped := hookKey("Stop", "/home/u/go/bin/demurrage run -- "+shQuote("python3 /a/slow_hook.py stop"))
	if plain == "" || plain != wrapped {
		t.Errorf("wrapped key %q != plain key %q", wrapped, plain)
	}
}

func TestRedactCmdSecretFlags(t *testing.T) {
	for in, want := range map[string]string{
		"API_TOKEN=abc ./hook":                       "API_TOKEN=<redacted> ./hook",
		"./hook --token abc --verbose":               "./hook --token <redacted> --verbose",
		"./hook --api-key=abc":                       "./hook --api-key=<redacted>",
		"./hook -password 'a b' x":                   "./hook -password <redacted> x",
		"./hook --client_secret \"s\"":               "./hook --client_secret <redacted>",
		`curl -H 'Authorization: Bearer abc' u`:      `curl -H 'Authorization: Bearer <redacted>' u`,
		"./hook --author bob --keyword k --monkey m": "./hook --author bob --keyword k --monkey m",
		"python3 /a/slow_hook.py stop":               "python3 /a/slow_hook.py stop",
	} {
		if got := redactCmd(in); got != want {
			t.Errorf("redactCmd(%q) = %q, want %q", in, got, want)
		}
	}
}
