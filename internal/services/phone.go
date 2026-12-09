package services

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/atlassian-labs/jsm-ops-migrator/internal/messages"
)

// The workspace's own screen takes a phone number for one when it starts
// with '+', as a number in a contact field does. A name, a description and
// a custom field value are free text, where people write a number as they
// dial it at home: "(415) 555-0142". These are the forms of such a number,
// which the step withholds as well.
//
// Each form is a trade between a number that is kept and a text that is
// withheld for nothing, which for a name means a service that is not
// migrated. What the forms leave out on purpose:
//   - A run of digits without any grouping. In this text it is far more
//     often an identifier, such as the number of a page in a link to a
//     runbook, so it counts only after a word or a sign that says what it
//     is, with nothing but a label between them (saidPhoneRe).
//   - A number of fewer than nine digits, and one without brackets or a
//     trunk 0 that has fewer than ten digits or fewer than three groups,
//     such as 555-0142, 115 550 142 and 41555 50142. A range, a list of
//     counts and a version have these shapes.
//   - Groups of four or more digits each, without a trunk 0. Few numbers
//     are written so, and a list of ports or of years is.
//   - A number right after a letter or an underscore, such as
//     tel415-555-0142, which is the shape of an identifier.
//
// And what they take for a number that is none: a list of counts of two or
// three digits, such as "10 20 30 40 50", a count written in thousands, a
// name with numbered parts, such as k8s-prod-01-02-03-04-05, and groups
// after one that starts with 0. The tests pin both lists, so a change to a
// form shows which way it moves the trade.
const (
	// groupSep stands between two groups of a number: a space, a dot or a
	// hyphen, where a space can follow the dot or the hyphen, or stand on
	// both sides of the hyphen.
	groupSep = `(?:[.\-] ?| - | )`
	// areaSep stands after the first group, where a slash is written too:
	// 030/12345678.
	areaSep = `(?:[.\-/] ?| [\-/] | )`
)

var (
	// An area code in brackets and the rest: (415) 555-0142, (030) 12345678.
	bracketPhoneRe = phoneForm(`\(\d{1,5}\)` + areaSep + `?\d{2,9}(?:` + groupSep + `\d{2,5}){0,3}`)
	// Three to six groups: 415-555-0142, 0212 555 01 42, 1 415 555 0142.
	groupedPhoneRe = phoneForm(`\b\d{1,5}` + areaSep + `\d{2,5}(?:` + groupSep + `\d{2,5}){1,4}`)
	// Two groups after a trunk 0: 0171 1234567, 030/12345678.
	trunkPhoneRe = phoneForm(`\b0\d{1,5}` + areaSep + `\d{5,9}`)
	// Three to five groups after a trunk 0: 02 123 45 67, 089 123 456.
	trunkGroupsRe = phoneForm(`\b0\d{1,4}` + areaSep + `\d{2,5}(?:` + groupSep + `\d{2,5}){1,3}`)
	// A run of seven to fifteen digits after a word or a sign that says it
	// is a number: "Hotline: 4155550142", "tel:4155550142", "Phone number
	// 4155550142". Groups after such a word are left to the forms above:
	// "Mobile 2025 2026 roadmap" holds no number.
	saidPhoneRe = phoneForm(`(?i)(?:(?:^|[^\pL\pN])(?:` + phoneWords + `)|[` + phoneSigns + `])` + saidLabel + `[^\pL\pN]{0,6}\d{7,15}`)
	// A word that is nothing but a phone word.
	phoneWordRe = regexp.MustCompile(`(?i)^(?:` + phoneWords + `)$`)
)

// phoneWords say that what follows is a phone number. They are few on
// purpose. "Call", "ring", "pager", "sms" and "dial" are what services do
// all day, and "Call 1234567 times" is no number.
const phoneWords = `phone|telephone|tel|fax|mobile|cell|hotline|whatsapp`

// phoneSigns are the signs that stand for such a word: the telephones, the
// telephone receiver and the mobile phone.
const phoneSigns = `\x{260E}\x{260F}\x{2706}\x{1F4DE}\x{1F4F1}`

// saidLabel is what people write between the word and the number: "Phone
// number 4155550142", "Tel. no. 4155550142", "Mobile number is 4155550142".
// Any other word between them ends it: "Mobile app 4155550142" names no
// number.
const saidLabel = `(?:[^\pL\pN]{0,3}(?:numbers?|nos?|nr|num))?(?:[^\pL\pN]{1,3}(?:is|are))?`

// phoneForm compiles a form of a number, which is the first group of the
// pattern. A number ends before anything that is no digit, so a letter can
// follow it at once, as in 415-555-0142x12. The pattern takes that
// character, because it cannot look ahead.
func phoneForm(number string) *regexp.Regexp {
	return regexp.MustCompile(`(` + number + `)(?:[^0-9]|$)`)
}

// octet is one of the four numbers of an IPv4 address.
const octet = `(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)`

// What has the groups of a number and is none: a UUID, a date, and the name
// a host gets from its IPv4 address. They are taken out before the text is
// searched, so a number beside one is still found. Only the numbers of an
// address make such a name: other groups after "ip-" can be a number.
var notPhoneRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}\b`),
	regexp.MustCompile(`\b(?:19|20)\d\d[.\-/](?:0?[1-9]|1[0-2])[.\-/](?:0?[1-9]|[12]\d|3[01])\b`),
	regexp.MustCompile(`\b(?:0?[1-9]|[12]\d|3[01])[.\-/](?:0?[1-9]|1[0-2])[.\-/](?:19|20)\d\d\b`),
	regexp.MustCompile(`(?i)\bip-(?:` + octet + `-){3}` + octet + `\b`),
}

// An IPv4 address is taken out as well, but only one that is a whole run of
// groups joined by dots: four of the five groups of 01.23.45.67.89 have the
// form of an address too.
var (
	dottedRe = regexp.MustCompile(`\b\d+(?:\.\d+)+\b`)
	ipv4Re   = regexp.MustCompile(`^(?:` + octet + `\.){3}` + octet + `$`)
)

// The fewest digits of a number in each form. Brackets and a trunk 0 say
// more than groups do, so fewer digits are enough with them. No form has a
// most: two numbers side by side are one match of twenty digits.
const (
	minBracketPhone = 9
	minGroupedPhone = 10
	minTrunkPhone   = 9
)

// nationalPhone reports whether s holds a phone number written without its
// country code.
func nationalPhone(s string) bool {
	if !strings.ContainsAny(s, "0123456789") {
		return false
	}
	for _, re := range notPhoneRes {
		// A line break ends a word and joins no groups.
		s = re.ReplaceAllString(s, "\n")
	}
	s = dottedRe.ReplaceAllStringFunc(s, func(run string) string {
		if ipv4Re.MatchString(run) {
			return "\n"
		}
		return run
	})
	return holdsNumber(bracketPhoneRe, s, minBracketPhone, false) || holdsNumber(groupedPhoneRe, s, minGroupedPhone, true) ||
		holdsNumber(trunkPhoneRe, s, minTrunkPhone, false) || holdsNumber(trunkGroupsRe, s, minTrunkPhone, false) ||
		saidPhoneRe.MatchString(s)
}

// holdsNumber reports whether a number that form finds in s has at least
// fewest digits. With shortGroup, one of its groups must also have fewer
// than four digits: groups alone, without brackets or a trunk 0, are a
// number only then.
func holdsNumber(form *regexp.Regexp, s string, fewest int, shortGroup bool) bool {
	for {
		m := form.FindStringSubmatchIndex(s)
		if m == nil {
			return false
		}
		digits, short := 0, false
		for _, group := range strings.FieldsFunc(s[m[2]:m[3]], func(r rune) bool { return r < '0' || r > '9' }) {
			digits += len(group)
			short = short || len(group) < 4
		}
		if digits >= fewest && (short || !shortGroup) {
			return true
		}
		// On from the end of the number, not of the match: the character
		// that ends one number can stand before the next.
		s = s[m[3]:]
	}
}

// plain is s as it reads, in the characters the screens know a number by:
// on one line and without what does not show (messages.OneLine), with every
// dash as a hyphen, every decimal digit of any script as its ASCII digit,
// and every fullwidth form as the ASCII character it stands for. A number
// typed with a no-break space, a non-breaking hyphen or fullwidth digits is
// the same number to whoever reads it.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r < utf8.RuneSelf:
			return r
		case r >= 0xFF01 && r <= 0xFF5E:
			// The fullwidth forms stand in the order of ASCII, from '!' to '~'.
			return r - 0xFEE0
		case r == 0x2212 || unicode.Is(unicode.Pd, r):
			return '-'
		}
		return asciiDigit(r)
	}, messages.OneLine(s))
}

// asciiDigit is the ASCII digit of a decimal digit of any script, and r
// itself for anything else. Unicode gives the digits of a script ten code
// points that follow each other, from 0 to 9, which a test holds its tables
// to.
func asciiDigit(r rune) rune {
	for _, digits := range unicode.Nd.R16 {
		if r >= rune(digits.Lo) && r <= rune(digits.Hi) {
			return '0' + (r-rune(digits.Lo))%10
		}
	}
	for _, digits := range unicode.Nd.R32 {
		if r >= rune(digits.Lo) && r <= rune(digits.Hi) {
			return '0' + (r-rune(digits.Lo))%10
		}
	}
	return r
}
