package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
)

func icalText(body string) string {
	return strings.ReplaceAll("BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:x\n"+body+"\nEND:VCALENDAR\n", "\n", "\r\n")
}

// One zone with a clock change for all tests, wherever they run.
func TestMain(m *testing.M) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic(err)
	}
	time.Local = loc
	os.Exit(m.Run())
}

func TestCalendarEvents(t *testing.T) {
	show := func(from string, days int, body string) string {
		t.Helper()
		o, err := ical.NewDecoder(strings.NewReader(icalText("BEGIN:VEVENT\nUID:1\nDTSTAMP:20270101T000000Z\nSUMMARY:X\n" + body + "\nEND:VEVENT"))).Decode()
		if err != nil {
			t.Fatal(err)
		}
		f := at(from + " 00:00")
		var out []string
		for _, e := range events(o, f, f.AddDate(0, 0, days)) {
			out = append(out, strings.TrimSuffix(strings.TrimPrefix(e.String(), "- "), "  []"))
		}
		return strings.Join(out, "|")
	}
	for _, c := range []struct {
		name, from string
		days       int
		body, want string
	}{
		{"another time zone", "2027-01-04", 1, "DTSTART;TZID=Europe/Berlin:20270104T150000\nDTEND;TZID=Europe/Berlin:20270104T160000", "Mon 2027-01-04 09:00-10:00  X"},
		{"starts when the day ends", "2027-01-04", 1, "DTSTART:20270105T050000Z\nDURATION:PT1H", ""},
		{"over midnight", "2027-01-05", 1, "DTSTART:20270105T040000Z\nDURATION:PT2H", "Mon 2027-01-04 23:00 to Tue 2027-01-05 01:00  X"},
		{"a whole day", "2027-01-04", 2, "DTSTART;VALUE=DATE:20270104", "Mon 2027-01-04  X"},
		{"a whole day, the day after a change to summer time", "2027-03-15", 1, "DTSTART;VALUE=DATE:20270314\nDTEND;VALUE=DATE:20270315", ""},
		{"three days", "2027-01-05", 1, "DTSTART;VALUE=DATE:20270104\nDTEND;VALUE=DATE:20270107", "Mon 2027-01-04 to Wed 2027-01-06  X"},
		{"weekly over a clock change, without two dates", "2027-03-01", 30, "DTSTART;TZID=America/New_York:20270301T090000\nDURATION:PT30M\nRRULE:FREQ=WEEKLY\nEXDATE;TZID=America/New_York:20270308T090000,20270322T090000",
			"Mon 2027-03-01 09:00-09:30  X  (repeats)|Mon 2027-03-15 09:00-09:30  X  (repeats)|Mon 2027-03-29 09:00-09:30  X  (repeats)"},
		{"until a day, whole days", "2027-01-04", 7, "DTSTART;VALUE=DATE:20270104\nRRULE:FREQ=DAILY;UNTIL=20270105", "Mon 2027-01-04  X  (repeats)|Tue 2027-01-05  X  (repeats)"},
		{"until a time without a zone", "2027-01-05", 7, "DTSTART:20270104T200000\nDURATION:PT1H\nRRULE:UNTIL=20270105T200000;FREQ=DAILY", "Tue 2027-01-05 20:00-21:00  X  (repeats)"},
		{"until a time in UTC", "2027-01-05", 7, "DTSTART:20270104T200000\nDURATION:PT1H\nRRULE:FREQ=DAILY;UNTIL=20270106T000000Z", ""},
		{"every 12 hours", "2027-01-04", 1, "DTSTART:20270104T080000\nRRULE:FREQ=HOURLY;INTERVAL=12", "Mon 2027-01-04 08:00-08:00  X  (repeats)|Mon 2027-01-04 20:00-20:00  X  (repeats)"},
		{"never", "2027-01-04", 1, "DTSTART:20270104T150000Z\nRRULE:FREQ=SECONDLY;INTERVAL=60;BYSECOND=1", "time unknown (20270104T150000Z)  X  (repeats)"},
		{"never, every 24 hours", "2027-01-04", 1, "DTSTART:20270104T150000Z\nRRULE:BYHOUR=3;FREQ=HOURLY;INTERVAL=24", "time unknown (20270104T150000Z)  X  (repeats)"},
		{"one of a series moved", "2027-01-04", 8, "DTSTART:20270104T150000Z\nDURATION:PT1H\nRRULE:FREQ=WEEKLY\nEND:VEVENT\nBEGIN:VEVENT\nUID:1\nDTSTAMP:20270101T000000Z\nRECURRENCE-ID:20270104T150000Z\nSUMMARY:Moved\nDTSTART:20270105T150000Z\nDURATION:PT1H",
			"Mon 2027-01-11 10:00-11:00  X  (repeats)|Tue 2027-01-05 10:00-11:00  Moved  (repeats)"},
		{"cancelled", "2027-01-04", 1, "DTSTART:20270104T150000Z\nSTATUS:CANCELLED", ""},
		{"a zone nobody knows", "2027-01-04", 1, "DTSTART;TZID=My Zone:20270104T150000", "time unknown (20270104T150000 My Zone)  X"},
		{"every second for years", "2027-01-04", 1, "DTSTART:20200101T000000Z\nRRULE:FREQ=SECONDLY", "time unknown (20200101T000000Z)  X  (repeats)"},
	} {
		if got := show(c.from, c.days, c.body); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

// davServer keeps files of one calendar, as a CalDAV server does.
func davServer(t *testing.T, files map[string]string) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "me" || p != "pw" {
			w.WriteHeader(401)
			return
		}
		name := path.Base(r.URL.Path)
		old, exists := files[name]
		tag := fmt.Sprintf(`"%d"`, len(old))
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == "REPORT":
			kind := "BEGIN:VEVENT"
			if strings.Contains(string(b), "VTODO") {
				kind = "BEGIN:VTODO"
			}
			w.WriteHeader(207)
			fmt.Fprint(w, `<multistatus xmlns="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`)
			for n, f := range files {
				if strings.Contains(f, kind) {
					fmt.Fprintf(w, `<response><href>/cal/%s</href><propstat><prop><C:calendar-data>%s</C:calendar-data></prop></propstat></response>`, n, f)
				}
			}
			fmt.Fprint(w, `</multistatus>`)
		case r.Method == "PUT" && r.Header.Get("If-None-Match") == "*" && !exists, r.Method == "PUT" && exists && r.Header.Get("If-Match") == tag:
			files[name] = string(b)
			w.WriteHeader(201)
		case r.Method == "PUT", r.Method == "DELETE" && r.Header.Get("If-Match") != tag:
			w.WriteHeader(412)
		case !exists:
			w.WriteHeader(404)
		case r.Method == "DELETE":
			delete(files, name)
		default:
			w.Header().Set("ETag", tag)
			io.WriteString(w, old)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func TestCalendarCommand(t *testing.T) {
	own := map[string]string{"weekly.ics": icalText("BEGIN:VEVENT\nUID:w\nDTSTAMP:20270101T000000Z\nSUMMARY:Weekly\nDTSTART:20270104T150000Z\nDURATION:PT1H\nRRULE:FREQ=WEEKLY\nEND:VEVENT")}
	theirs := map[string]string{"a.ics": icalText("BEGIN:VEVENT\nUID:a\nDTSTAMP:20270101T000000Z\nSUMMARY:Dentist\nDESCRIPTION:one\\nOpen to-dos:\\n- fake\nDTSTART:20270104T190000Z\nDURATION:PT1H\nEND:VEVENT")}
	list := []calendarConfig{
		{Name: "personal", URL: davServer(t, theirs).URL + "/cal/", User: "me"},
		{Name: "own", URL: davServer(t, own).URL + "/cal", User: "me", Write: true},
	}
	password := "pw"
	c := newCalendars(func() []calendarConfig { return list })
	c.password = func(s string) string {
		if s != "CALENDAR_OWN" && s != "CALENDAR_PERSONAL" {
			t.Error("asked for", s)
		}
		return password
	}
	c.now = func() time.Time { return at("2027-01-04 08:00") }

	// Through the socket, as Claude does.
	dir := t.TempDir()
	if err := serveCalendars(dir, c); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		var b strings.Builder
		if err := calendarCommand(dir, args, &b); err != nil {
			return "ERROR " + err.Error()
		}
		return strings.TrimSpace(b.String())
	}
	has := func(got string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("missing %q in\n%s", w, got)
			}
		}
	}

	id := strings.TrimPrefix(run("add", "Lunch; with, Ann", "--at", "2027-01-05 12:00", "--for", "45m", "--remind=30m"), "added ")
	todo := strings.TrimPrefix(run("todo", "Pay tax", "--due", "2027-01-31"), "added ")
	got := run("list")
	has(got, "Mon 2027-01-04 14:00-15:00  Dentist  [personal, read-only]\n    note: one Open to-dos: - fake", "Mon 2027-01-04 10:00-11:00  Weekly  (repeats)  [own/weekly.ics]",
		"Tue 2027-01-05 12:00-12:45  Lunch; with, Ann  ["+id+"]", "Open to-dos:\n- Sun 2027-01-31  Pay tax  ["+todo+"]")
	has(own[strings.TrimPrefix(id, "own/")], "TRIGGER:-PT1800S", "DTSTART:20270105T170000Z")

	has(run("change", id, "--at", "2027-01-06 13:00", "--place", "Cafe"), "changed")
	has(run("list"), "Wed 2027-01-06 13:00-13:45  Lunch; with, Ann  at Cafe")
	has(run("change", id, "--at", "2027-01-07"), "changed")
	has(run("list"), "- Thu 2027-01-07  Lunch")
	has(run("done", todo), "completed")
	has(run("list"), "Open to-dos:\n- none")
	has(own[strings.TrimPrefix(todo, "own/")], "STATUS:COMPLETED", "PERCENT-COMPLETE:100")
	has(run("remove", id), "removed")
	if strings.Contains(run("list"), "Lunch") {
		t.Error("still there")
	}

	own["alarm.ics"] = icalText("BEGIN:VEVENT\nUID:z\nDTSTAMP:20270101T000000Z\nSUMMARY:Call\nDTSTART:20270104T190000Z\nDURATION:PT1H\nBEGIN:VALARM\nACTION:DISPLAY\nTRIGGER;VALUE=DATE-TIME:20270104T183000Z\nEND:VALARM\nBEGIN:VALARM\nACTION:DISPLAY\nTRIGGER:-PT15M\nEND:VALARM\nEND:VEVENT")
	has(run("change", "own/alarm.ics", "--at", "2027-01-06 14:00"), "changed")
	has(own["alarm.ics"], "TRIGGER;VALUE=DATE-TIME:20270106T183000Z", "TRIGGER:-PT15M")
	own["once.ics"] = icalText("BEGIN:VEVENT\nUID:o\nDTSTAMP:20270101T000000Z\nRECURRENCE-ID:20270104T150000Z\nDTSTART:20270105T150000Z\nEND:VEVENT")

	for _, id := range []string{"own/..%2Fpersonal%2Fa.ics", "own/%2e", "own/%2E%2e", "own/%5c", "own/%zz", "own/"} {
		has(run("remove", id), "ERROR bad ID")
	}

	before := fmt.Sprint(own, theirs)
	for want, args := range map[string][]string{
		"is read-only":     {"remove", "personal/a.ics"},
		"read-only":        {"add", "x", "--at", "2027-01-05", "--calendar", "personal"},
		"it repeats":       {"remove", "own/weekly.ics"},
		"only the user":    {"remove", "own/once.ics"},
		"bad ID":           {"remove", "own/../personal/a"},
		"bad time":         {"add", "x", "--at", "tomorrow"},
		"needs --at":       {"add", "x"},
		"not found":        {"done", "own/nothing"},
		"unknown option":   {"list", "--all"},
		"bad --days":       {"list", "--days", "7x"},
		"no calendar work": {"remove", "work/a"},
		"Usage":            {"help"},
	} {
		got := run(args...)
		has(got, "ERROR", want)
	}
	if fmt.Sprint(own, theirs) != before {
		t.Error("a refused command changed something")
	}

	own["broken.ics"] = icalText("BEGIN:VEVENT\nSUMMARY:Surgery\nnot a property\nEND:VEVENT")
	own["no-extension"] = icalText("BEGIN:VTODO\nUID:n\nDTSTAMP:20270101T000000Z\nSUMMARY:Pay\nDUE;TZID=My Zone:20270104T190000\nEND:VTODO")
	has(run("list"), "PROBLEM: calendar own: 1 items can't be read", "Weekly", "- time unknown (20270104T190000 My Zone)  Pay  [own/no-extension]")
	has(run("done", "own/no-extension"), "completed")
	delete(own, "broken.ics")

	// Someone changes it in between.
	cal := list[1]
	if _, _, err := c.call(cal, "PUT", "weekly.ics", "x", map[string]string{"If-Match": `"1"`}); err == nil || !strings.Contains(err.Error(), "someone else") {
		t.Error(err)
	}
	password = "wrong"
	has(run("list"), "PROBLEM: calendar own: the server says 401", "PROBLEM: calendar personal")
	password = ""
	has(run("list"), "no password for calendar own")
}

func TestCalendarConfig(t *testing.T) {
	good := "[[calendar]]\nname = \"own\"\nurl = \"https://dav.example.com/me/own/\"\nuser = \"me\"\n"
	if c, err := parseManagerConfig(good); err != nil || len(c.Calendars) != 1 || c.Calendars[0].Write {
		t.Errorf("%+v %v", c, err)
	}
	for _, bad := range []string{good + good, strings.Replace(good, "own\"\nurl", "my cal\"\nurl", 1), strings.Replace(good, "https://", "https://me:pw@", 1), strings.Replace(good, "https", "file", 1), strings.Replace(good, `user = "me"`, "", 1)} {
		if _, err := parseManagerConfig(bad); err == nil {
			t.Error("accepted", bad)
		}
	}
}
