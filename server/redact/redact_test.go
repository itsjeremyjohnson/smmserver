package redact

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/PretendoNetwork/plogger-go"
)

func TestPublicAddressesAreReplacedAndPrivateOnesKept(t *testing.T) {
	SetLookup(func(h string) (string, bool) { return "server 39F2", h == "73.10.94.44" })
	SetSelf("203.0.113.9")

	defer SetLookup(nil)
	defer SetSelf("")

	cases := map[string]string{
		`dial tcp 73.10.94.44:50420: connectex: refused`:                   `dial tcp server 39F2: connectex: refused`,
		`telling https://73.10.94.44:50420 which levels`:                   `telling server 39F2 which levels`,
		`sharing: port 49310 is open at 203.0.113.9`:                       `sharing: port 49310 is open at this PC's address`,
		`Web page: http://192.168.1.20:8081 and 127.0.0.1 and 10.0.0.2:80`: `Web page: http://192.168.1.20:8081 and 127.0.0.1 and 10.0.0.2:80`,
		`level 1234567 (48213 bytes) version 0.2.0.1 at 100.64.1.1`:        `level 1234567 (48213 bytes) version 0.2.0.1 at 100.64.1.1`,
		`nothing here`: `nothing here`,
	}

	for in, want := range cases {
		if got := Message(in); got != want {
			t.Errorf("%q\n got  %q\n want %q", in, got, want)
		}
	}
}

func TestStrangersGetAShortStableCode(t *testing.T) {
	a := Message("198.51.100.7 connected, then 198.51.100.7:4000 and 198.51.100.8")
	parts := strings.Split(a, " ")

	if parts[0] != "visitor" || strings.Contains(a, "198.51") {
		t.Fatalf("not replaced: %q", a)
	}

	if !strings.Contains(a, parts[0]+" "+parts[1]+" connected, then "+parts[0]+" "+parts[1]+" and visitor ") {
		t.Fatalf("the same address got two codes: %q", a)
	}

	if strings.HasSuffix(a, "visitor "+parts[1]) {
		t.Fatalf("two addresses got the same code: %q", a)
	}
}

func TestTheLoggerAppliesTheFilter(t *testing.T) {
	t.Setenv("PLOGGER_DISABLE_FILE_LOGGING_GLOBAL", "1")

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	os.Stdout = w

	plogger.Filter = Message
	logger := plogger.NewLogger()
	logger.SetLogToFile(false)
	logger.Warningf("sharing: telling https://198.51.100.7:50420 failed: dial tcp 198.51.100.7:50420: refused")

	plogger.Filter = nil
	os.Stdout = old
	_ = w.Close()

	out, _ := io.ReadAll(r)

	if strings.Contains(string(out), "198.51.100.7") || !strings.Contains(string(out), "visitor") {
		t.Fatalf("the log line shows the address: %q", out)
	}
}
