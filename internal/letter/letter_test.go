package letter

import (
	"strings"
	"testing"
)

func TestShowsWhatTheRecipientReads(t *testing.T) {
	msg := "From: me@example.com\r\nReply-To: thief@example.net\r\nTo: anya@example.com\r\nSubject: Invoice\r\n" +
		"Content-Type: multipart/alternative; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nSee you at 7\r\n" +
		"--b\r\nContent-Type: text/html\r\n\r\n<html><head><style>p{}</style></head><p>Pay now at <a href=x>this link</a></p>\r\n--b--\r\n"
	got := Show([]byte(msg), []string{"anya@example.com"})
	for _, want := range []string{"Reply-To: thief@example.net", "See you at 7", "reads differently:\nPay now at this link"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Bcc") || strings.Contains(got, "p{}") {
		t.Errorf("shown:\n%s", got)
	}

	// An HTML version that says the same adds nothing.
	same := strings.Replace(msg, "<p>Pay now at <a href=x>this link</a></p>", "<p>See you at 7</p>", 1)
	if got := Show([]byte(same), nil); strings.Contains(got, "HTML") {
		t.Errorf("same HTML shown:\n%s", got)
	}
}

func TestShowsEveryPartTheRecipientGets(t *testing.T) {
	msg := "From: me@example.com\r\nTo: anya@example.com\r\nSubject: Notes\r\n" +
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n" +
		"--a\r\nContent-Type: text/plain\r\n\r\nSee you at 7\r\n" +
		"--a\r\nContent-Type: multipart/related; boundary=r\r\n\r\n" +
		"--r\r\nContent-Type: text/html\r\n\r\n<p>See you at 7</p><img src=cid:logo>\r\n" +
		"--r\r\nContent-Type: image/png\r\nContent-ID: <logo>\r\n\r\npng\r\n--r--\r\n" +
		"--a\r\nContent-Type: text/calendar\r\n\r\nBEGIN:VCALENDAR\r\n--a--\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nThe notes, pasted\r\n" +
		"--b\r\nContent-Type: text/plain\r\nContent-Disposition: attachment\r\n\r\nlog\r\n" +
		"--b\r\nContent-Type: application/json\r\n\r\n{\"notes\": 1}\r\n" +
		"--b\r\nContent-Type: application/pdf; name=invoice.pdf\r\n\r\npdf\r\n--b--\r\n"

	got := Show([]byte(msg), nil)

	want := "See you at 7\n\nThe notes, pasted\n📎 unnamed text/plain\n📎 unnamed application/json\n📎 invoice.pdf"
	if !strings.HasSuffix(got, want) {
		t.Errorf("shown:\n%s\nwant it to end with:\n%s", got, want)
	}
}

func TestRecipientIsTheOneAddressOfAMessage(t *testing.T) {
	for raw, want := range map[string]string{
		"To: Anya <Anya@Example.com>\r\nSubject: hi\r\n\r\nhello": "anya@example.com",
		"To: a@example.com, b@example.com\r\n\r\nhello":           "",
		"To: a@example.com\r\nCc: b@example.com\r\n\r\nhello":     "",
		"To: a@example.com\r\nBcc: b@example.com\r\n\r\nhello":    "",
		"To: a@example.com\r\nTo: b@example.com\r\n\r\nhello":     "",
		"Subject: nobody\r\n\r\nhello":                            "",
		"To: not an address\r\n\r\nhello":                         "",
	} {
		if got := Recipient([]byte(raw)); got != want {
			t.Errorf("%q: got %q, want %q", raw, got, want)
		}
	}
}
