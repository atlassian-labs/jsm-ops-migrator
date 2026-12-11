package services

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/review"
)

// The numbers of these tests are made up from 555 01xx, the range North
// America keeps for fiction. Wherever a form has room for it, the number is
// a whole one, area code and all, with or without the country code 1, in
// whatever groups and signs the form asks for. A form of another length, or
// one that needs a trunk 0, gets the local number behind ones or zeros,
// which start no area code in that plan. So every number is nobody's as
// North America dials it, in whichever country's way it is written.
//
// A failure names its case and never prints the text: test output is no
// place for a phone number either.
type screenCase struct{ name, text string }

// withDigits is s with every ASCII digit as the digit of the script whose
// zero is zero, and every other character as it is.
func withDigits(zero rune, s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return zero + r - '0'
		}
		return r
	}, s)
}

// fullwidth is s in the fullwidth forms of its characters.
func fullwidth(s string) string {
	return strings.Map(func(r rune) rune {
		if r > ' ' && r <= '~' {
			return r + 0xFEE0
		}
		return r
	}, s)
}

func TestANumberIsWithheldHoweverItIsWritten(t *testing.T) {
	for _, tc := range []screenCase{
		// As it is dialed in the United States and Canada.
		{"brackets around the area code", "Call (415) 555-0142 for help"},
		{"brackets without a space", "(415)555-0142"},
		{"brackets before a run of seven", "(415) 5550142"},
		{"hyphens", "415-555-0142"},
		{"dots", "415.555.0142"},
		{"spaces", "415 555 0142"},
		{"a leading 1", "1-415-555-0142"},
		{"a leading 1 before brackets", "1 (415) 555-0142"},
		{"a leading 1 in brackets", "(1) 415-555-0142"},
		{"a toll-free number", "1-800-555-0199"},
		{"a slash after the area code", "415/555-0142"},
		{"spaces around the hyphens", "415 - 555 - 0142"},
		{"two spaces between the groups", "415  555  0142"},

		// What the patterns once hid themselves.
		{"an extension right after the number", "415-555-0142x123"},
		{"an underscore right after the number", "415-555-0142_oncall"},
		{"a letter right after brackets", "(415) 555-0142b"},
		{"two numbers side by side", "415-555-0142 415-555-0143"},
		{"a number after other digits", "Room 1234 56 415 555 0142"},
		{"five groups joined by dots, four of them like an address", "14.15.55.50.142"},
		{"five groups joined by dots, four of them like an address, in a sentence", "On call 14.15.55.50.142 at night"},
		// The bracket that ends what is too short for a number begins one.
		{"a number right after brackets with too few digits", "(12)345(415) 555-0142"},

		// The same digits in other characters.
		{"no-break spaces", "415\u00a0555\u00a00142"},
		{"narrow no-break spaces", "415\u202f555\u202f0142"},
		{"thin spaces", "415\u2009555\u20090142"},
		{"an ideographic space", "(415)\u3000555-0142"},
		{"non-breaking hyphens", "415\u2011555\u20110142"},
		{"hyphens of U+2010", "415\u2010555\u20100142"},
		{"en dashes", "415\u2013555\u20130142"},
		{"em dashes", "415\u2014555\u20140142"},
		{"minus signs", "415\u2212555\u22120142"},
		{"a non-breaking hyphen after brackets", "(415) 555\u20110142"},
		{"a no-break space after brackets", "(415)\u00a0555-0142"},
		{"fullwidth digits and signs", fullwidth("(415)555-0142")},
		{"fullwidth digits between ASCII hyphens", withDigits('\uff10', "415-555-0142")},
		{"Arabic-Indic digits", withDigits('\u0660', "415-555-0142")},
		{"extended Arabic-Indic digits", withDigits('\u06f0', "415-555-0142")},
		{"Devanagari digits", withDigits('\u0966', "415-555-0142")},
		{"Thai digits in brackets", withDigits('\u0e50', "(415) 555-0142")},
		{"zero-width spaces inside the number", "415-\u200b555-\u200b0142"},
		{"a line break after the area code", "(415)\n555-0142"},
		{"a line break inside the number", "415-555-\n0142"},
		{"a line break after the first hyphen", "415-\n555-0142"},
		{"a Windows line break inside the number", "415 555\r\n0142"},
		{"tabs", "415\t555\t0142"},
		// Only the text as it is has a word boundary here: without the
		// zero-width space, the number is the end of a word.
		{"a zero-width space between a letter and the number", "x\u200b415-555-0142"},

		// The form the workspace's own screen knows, which reads only ASCII.
		{"a country code with no-break spaces", "+1\u00a0415\u00a0555\u00a00142"},
		{"a country code with non-breaking hyphens", "+1\u2011415\u2011555\u20110142"},
		{"a country code over a line break", "+1 415\n555 0142"},
		{"a country code in fullwidth", fullwidth("+1 415 555 0142")},
		// Without groups, no form of this step knows these: only that screen
		// does, once it reads them in ASCII.
		{"a country code and a run of digits, in fullwidth", fullwidth("+14155550142")},
		{"a country code and a run of Arabic-Indic digits", "+" + withDigits('\u0660', "14155550142")},
		{"a country code and a run of digits over a line break", "+1415\n5550142"},
		{"a JSM contact number with a non-breaking hyphen", "1\u20114155550142"},
		// Read without the zero-width space, this one is the end of a word,
		// which that screen takes for no number: it must see the text as it
		// is, too.
		{"a JSM contact number after a letter and a zero-width space", "x\u200b1-4155550142"},

		// After a trunk 0, as most of the world dials at home.
		{"two groups after a trunk 0", "0000 5550142"},
		{"a slash after the trunk code", "000/5550142"},
		{"a slash between spaces", "000 / 5550142"},
		{"a hyphen after the trunk code", "000-5550142"},
		{"brackets around the trunk code", "(000) 5550142"},
		{"four groups after a trunk 0", "0000 555 01 42"},
		{"five pairs", "00 05 55 01 42"},
		{"five pairs joined by hyphens", "00-05-55-01-42"},
		{"five pairs joined by dots", "00.05.55.01.42"},
		{"three and four and four", "000 0555 0142"},
		{"five and six", "00005 550142"},
		{"two and four and four in brackets", "(00) 0555 0142"},
		{"four and three and three", "0005 550 142"},
		{"hyphens after a trunk 0", "00-0555-0142"},
		{"nine digits in four groups", "00 555 01 42"},
		{"nine digits in three groups", "00 555 0142"},
		{"nine digits in threes", "005 550 142"},
		{"nine digits with brackets", "(00) 555 0142"},

		// Without a trunk 0, but with a group of fewer than four digits.
		{"three and four and four without a trunk 0", "141 5555 0142"},
		{"two and four and four without a trunk 0", "41 5555 0142"},
		{"brackets and five and four", "(14) 15555-0142"},

		// A run of digits directly after a word that says what it is.
		{"a run after hotline", "Hotline: 4155550142"},
		{"a run after phone", "On-call phone 4155550142"},
		{"a run after tel:", "tel:4155550142"},
		{"a run after tel: in angle brackets", "<tel:4155550142>"},
		{"a run after telephone, in brackets", "Telephone (4155550142)"},
		{"a run after fax and a hyphen", "Fax - 0005550142"},
		{"a run after MOBILE", "MOBILE 4155550142"},
		{"a run after cell", "cell=4155550142"},
		// With a label between the word and the number.
		{"a run after phone number", "Phone number 4155550142"},
		{"a run after phone number and a colon", "Phone number: 4155550142"},
		{"a run after phone numbers", "Phone numbers 4155550142, 4155550143"},
		{"a run after tel. no.", "Tel. no. 4155550142"},
		{"a run after mobile nr", "Mobile nr 4155550142"},
		{"a run after phone and a number sign", "Phone # 4155550142"},
		{"a run after phone number is", "The phone number is 4155550142."},
		{"a run after a phone word in bold", "**Phone:** 4155550142"},
		{"a run after a phone sign", "\u260e 4155550142"},
		{"a run after a receiver sign", "\U0001F4DE4155550142"},
		{"a run after WhatsApp", "WhatsApp 4155550142"},
		{"a run after a word joined by an underscore", "oncall_phone: 4155550142"},
		{"a run after a fullwidth word", fullwidth("Phone") + " 4155550142"},

		// Beside what is taken out before the search.
		{"a number after a date", "2026-01-15 (415) 555-0142"},
		{"a number after an IPv4 address", "10.20.30.40 415-555-0142"},
		{"a number after a UUID", "12345678-1234-1234-1234-123456789012 415-555-0142"},
		{"a number after a host name", "ip-10-20-30-40 415-555-0142"},
		// A host is named after an address, and these groups are none.
		{"groups after ip- that are no address", "ip-415-555-01-42"},
	} {
		got, ok := storable(tc.text)
		if ok || got != "" {
			t.Errorf("%s: the text is kept", tc.name)
		}
	}
}

func TestOrdinaryTextWithDigitsIsKept(t *testing.T) {
	for _, tc := range []screenCase{
		{"a date", "Deployed 2026-01-15"},
		{"a date and a time", "Deployed 2026-01-15T10:30:00Z"},
		{"a span of dates", "Freeze 2026-12-20 - 2027-01-05"},
		{"a date with dots", "Since 15.01.2026"},
		{"a date with slashes", "Since 15/01/2026"},
		{"office hours", "Mon-Fri 09:00-17:00"},
		{"an IPv4 address", "Host 10.20.30.40"},
		{"an IPv4 address and a port", "Host 10.20.30.40:8080"},
		{"a span of IPv4 addresses", "10.0.0.1-10.0.0.255"},
		{"two networks", "10.120.0.0/16 and 192.168.100.0/24"},
		{"three IPv4 addresses", "10.20.30.40 10.20.30.41 10.20.30.42"},
		{"a host named after its address", "Runs on ip-172-31-145-167.ec2.internal"},
		{"a host named after its address, in capitals", "IP-10-120-130-140"},
		{"a UUID", "Service 3f2b8c1e-7a4d-4e9b-a1c6-5d0e9f8b7a21"},
		{"a UUID of digits", "id 12345678-1234-1234-1234-123456789012"},
		{"a version", "Runs v2.10.15"},
		{"a version of four parts", "Browser 120.0.6099.109"},
		{"three ports", "Ports 8080 8443 9090"},
		{"three ports, one to a line", "Ports:\n8080\n8443\n9090"},
		{"three years", "Orders 2023 2024 2025"},
		{"an account ID in groups of four", "Account 1234-5678-9012"},
		{"a serial in groups of five", "SN 12345-67890-12345"},
		{"an amount", "Costs $1,234,567.89 per year"},
		{"coordinates", "At 37.7749 -122.4194"},
		{"a resource name with an account ID", "arn:aws:lambda:us-east-1:123456789012:function:checkout"},
		{"a link with a page ID", "Runbook: https://wiki.example.com/spaces/OPS/pages/9080706050/Runbook"},
		{"a link with numbers in its path", "https://example.com/teams/123/services/456/alerts/7890"},
		{"a time in seconds", "since 1700000000"},
		{"a span of counts", "Handles 100-200000 requests"},
		{"a ticket", "Ticket 2026-123456"},
		{"an extension", "Extension 1234"},
		{"two ports", "Ports 80 443"},
		{"a name with a year", "Checkout API v2 (2026)"},
		{"a name with a region", "payments-eu-west-1-prod-02"},
		{"a dash that is no hyphen", "Checkout \u2014 payments (v2)"},
		{"a name in fullwidth letters", fullwidth("Checkout API")},
		{"a name in another script", "\u6771\u4eac\u30b5\u30fc\u30d3\u30b9 \u7b2c2"},

		// A phone word says nothing of what does not follow it at once, or
		// is no run of seven to fifteen digits.
		{"a count after a phone word and another word", "Phone tree in runbook 1234567"},
		{"a build after a phone word and other words", "Mobile app build 1234567"},
		{"an address after a phone word", "Tel: 10.20.30.40"},
		{"pairs after a phone word", "Cell 12 34 56 78"},
		{"years after a phone word", "Mobile 2025 2026 roadmap"},
		{"six digits after a phone word", "Fax 123456"},
		{"sixteen digits after a phone word", "Fax 1234567890123456"},
		{"a word that only starts like a phone word", "telemetry 1234567 points"},
		{"a word that only ends like a phone word", "smartphone 1234567"},

		// The words services use all day are no phone words.
		{"a count after call", "Call 1234567 times"},
		{"a run after a phone word and a word that is no label", "Mobile app 4155550142"},
		{"a numbering plan", "Phone numbering 4155550142"},
		{"a ticket number", "Ticket number 4155550142"},
		{"hours after a phone word", "Hotline 09:00-17:00"},
		{"a date after a phone word", "Phone number 2026-01-15"},
		{"a count after call volume", "Call volume 1000000 per day"},
		{"a count after pager", "Pager 1000000"},
		{"a count after sms", "sms: 100000000 per month"},
		{"a time after dial", "Dial timeout 3000000 ms"},
		{"a size after ring", "ring buffer 1048576 entries"},
	} {
		got, ok := storable(tc.text)
		if !ok || got != tc.text {
			t.Errorf("%s: the text is withheld", tc.name)
			continue
		}
		// What the step keeps, the snapshot and the plan must take.
		if data, err := json.Marshal(got); err != nil || review.ScreenPayload(data) != nil {
			t.Errorf("%s: the snapshot would refuse the text that is kept", tc.name)
		}
	}
}

// The forms catch too much and too little. Both lists are what was decided
// to live with: a text here that changes sides changes the trade, and whoever
// makes that change says so by moving its case.
func TestWhatTheFormsGetWrongIsKnown(t *testing.T) {
	// Withheld for nothing. In a description that costs a manual task, and in
	// a name the service is not migrated until it is renamed in PagerDuty.
	for _, tc := range []screenCase{
		{"a list of counts", "Thresholds 10 20 30 40 50"},
		{"a long list of counts", "Retries after 100 200 400 800 1600 ms"},
		{"a list of counts, one to a line", "Thresholds:\n10\n20\n30\n40\n50"},
		{"a count in thousands", "Handles 1 000 000 000 events"},
		{"an amount with dots", "Budget 1.234.567.890"},
		{"a meeting ID", "Meeting 123 456 7890"},
		{"a host name with numbered parts", "k8s-prod-01-02-03-04-05"},
		{"numbered nodes", "nodes 01 02 03 04 05 06"},
		{"a build of four parts", "Build 10.0.19045.3803"},
		{"a build that starts with a year", "build 2026.11.3051.12"},
		{"a list of availabilities", "SLA 99.95 99.99 99.999"},
		{"an IPv4 address with leading zeros", "192.168.001.100"},
		{"office hours written with dots", "Mon-Fri 08.00-12.00 13.00-17.00"},
		{"a count in brackets before another", "Queue (12345) 67890"},
		{"a hardware address of digits", "MAC 00-11-22-33-44-55"},
		{"a ticket that starts with 0", "Ticket 0123-456789"},
		{"sizes after one that starts with 0", "Memory 0512 1024 2048"},
		{"a list after a number that starts with 0", "Shard 02 123 45 67"},
		{"an ID right after a phone word", "Cell 1234567 of the grid"},
	} {
		if _, ok := storable(tc.text); ok {
			t.Errorf("%s: the text is kept now, which is better: move the case to the texts that are kept", tc.name)
		}
	}

	// Kept, although a reader takes it for a number.
	for _, tc := range []screenCase{
		{"a run of digits alone", "4155550142"},
		{"a run after an everyday word", "Call 4155550142"},
		{"a run after pager", "Pager 4155550142"},
		{"a run after a label alone", "Number 4155550142"},
		{"groups after a phone word", "Tel. 15 55 01 42"},
		{"a run after a phone word and another word", "Phone of the lead 4155550142"},
		{"a run before a phone word", "4155550142 (mobile)"},
		{"seven digits", "555-0142"},
		{"nine digits without a trunk 0", "115 550 142"},
		{"eight digits in pairs", "15 55 01 42"},
		{"eight digits in two groups", "1555 0142"},
		{"eight digits after a trunk 0", "000 55501"},
		{"eight digits with brackets", "(000) 55501"},
		{"ten digits in two groups", "41555 50142"},
		{"an area code and a run of seven", "415 5550142"},
		{"groups of four without a trunk 0", "1111 1555 0142"},
		{"a number right after a word", "tel415-555-0142"},
		{"a number right after an underscore", "oncall_415-555-0142"},
		{"underscores between the groups", "415_555_0142"},
		{"middle dots between the groups", "415\u00b7555\u00b70142"},
		{"soft hyphens as the only separators", "415\u00ad555\u00ad0142"},
		{"the katakana long mark as a dash", "00\u30fc0555\u30fc0142"},
	} {
		if _, ok := storable(tc.text); !ok {
			t.Errorf("%s: the text is withheld now, which is better: move the case to the numbers that are withheld", tc.name)
		}
	}
}

func TestTheScreensReadATextAsItReads(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"spaces of every kind", "a\u00a0b\u202fc\u2009d\u3000e\tf  g", "a b c d e f g"},
		{"line breaks", "a\nb\r\nc\u2028d", "a b c d"},
		{"what does not show", "a\u200bb\u00adc\u200dd\ufeffe\u202ef", "abcdef"},
		{"dashes", "a\u2010b\u2011c\u2012d\u2013e\u2014f\u2015g\u2212h\ufe63i", "a-b-c-d-e-f-g-h-i"},
		{"fullwidth forms", fullwidth("+1 (415) 555-0142 / Tel."), "+1 (415) 555-0142 / Tel."},
		{"digits of other scripts", withDigits('\u0660', "0123456789") + withDigits('\u06f0', "0123456789") + withDigits('\u0966', "0123456789") + withDigits('\U0001d7ce', "0123456789"),
			strings.Repeat("0123456789", 4)},
		{"what is no digit, dash or space", "Stra\u00dfe \u6771\u4eac caf\u00e9 \u2460 \u00bd", "Stra\u00dfe \u6771\u4eac caf\u00e9 \u2460 \u00bd"},
		{"plain ASCII", "Checkout API (v2) 415-555-0142", "Checkout API (v2) 415-555-0142"},
	} {
		if got := plain(tc.text); got != tc.want {
			t.Errorf("%s: read as %+q, want %+q", tc.name, got, tc.want)
		}
	}
}

// asciiDigit finds a digit's value by its place in its range of the table,
// which holds only while every range is whole runs of 0 to 9.
func TestTheDecimalDigitsOfUnicodeComeInRunsOfTen(t *testing.T) {
	ranges := 0
	check := func(lo, hi, stride rune) {
		ranges++
		if stride != 1 || (hi-lo+1)%10 != 0 {
			t.Errorf("the digits %U to %U are not runs of ten", lo, hi)
		}
	}
	for _, r := range unicode.Nd.R16 {
		check(rune(r.Lo), rune(r.Hi), rune(r.Stride))
	}
	for _, r := range unicode.Nd.R32 {
		check(rune(r.Lo), rune(r.Hi), rune(r.Stride))
	}
	if ranges == 0 {
		t.Fatal("the table of decimal digits is empty")
	}
	// The zero of a few scripts, and so the start of its run.
	for _, zero := range []rune{'0', '\u0660', '\u06f0', '\u07c0', '\u0966', '\u09e6', '\u0e50', '\uff10', '\U0001d7ce', '\U0001d7f6'} {
		for i := range rune(10) {
			if got := asciiDigit(zero + i); got != '0'+i {
				t.Errorf("%U is read as %q, want %q", zero+i, got, '0'+i)
			}
		}
	}
	for _, r := range "aZ-+ \u00e9\u2460\u00bd\u2082" {
		if got := asciiDigit(r); got != r {
			t.Errorf("%U is no decimal digit, and is read as %q", r, got)
		}
	}
}
