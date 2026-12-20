package race_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/MihaiLupoiu/wodbuster-bot/pkg/wodbuster"
	"github.com/MihaiLupoiu/wodbuster-bot/pkg/wodbuster/race"
	"github.com/MihaiLupoiu/wodbuster-bot/pkg/wodbuster/wodbustertest"
)

var (
	monday = wodbuster.NewDate(2026, time.August, 31)
	at7    = wodbuster.TimeOfDay{Hour: 7}
)

func client(t *testing.T, srv *wodbustertest.Server) *wodbuster.Client {
	t.Helper()
	c, err := wodbuster.NewClient(srv.Session(), wodbuster.WithHTTPClient(srv.HTTPClient()))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func goal(waitlist bool) race.Goal {
	return race.Goal{
		Target:   wodbuster.Target{Date: monday, Start: at7, Name: "Wod"},
		Waitlist: waitlist,
	}
}

func fastOptions() race.Options {
	return race.Options{
		PollEvery:   20 * time.Millisecond,
		StartBefore: 50 * time.Millisecond,
		GiveUpAfter: 5 * time.Second,
		Attempts:    3,
	}
}

// The whole point: keep asking while the day is unpublished, then book the
// instant it appears.
func TestChaseWaitsForPublicationThenBooks(t *testing.T) {
	srv := wodbustertest.New(t)
	id := srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday, Capacity: 12, Booked: 11})
	srv.PublishAfter(400 * time.Millisecond)

	start := time.Now()
	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, fastOptions())

	if len(results) != 1 {
		t.Fatalf("got %d results", len(results))
	}
	r := results[0]
	if r.Outcome != race.OutcomeBooked {
		t.Fatalf("outcome = %v, err = %v", r.Outcome, r.Err)
	}
	if srv.ClassOf(r.Class.ID) != id {
		t.Errorf("resolved the wrong class: %s", r.Class.ID)
	}
	if srv.Count("LoadClass") < 5 {
		t.Errorf("expected repeated polling, got %d calls", srv.Count("LoadClass"))
	}
	if srv.Count("Calendario_Inscribir") != 1 {
		t.Errorf("expected exactly one booking call, got %d", srv.Count("Calendario_Inscribir"))
	}
	// It must react within about one poll interval of publication.
	if took := time.Since(start); took > 700*time.Millisecond {
		t.Errorf("reacted too slowly: %v", took)
	}
}

// Losing the race: retry, then fall back to the waiting list.
func TestChaseFallsBackToWaitlist(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday, Capacity: 12, Booked: 12})
	srv.RejectBookings("La clase está completa")

	o := fastOptions()
	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, o)

	if results[0].Outcome != race.OutcomeWaitlisted {
		t.Fatalf("outcome = %v, err = %v", results[0].Outcome, results[0].Err)
	}
	// Full is the one refusal worth acting on rather than retrying: the
	// waiting list takes over at the first one, not after a fixed count.
	if got := srv.Count("Calendario_Inscribir"); got != 1 {
		t.Errorf("booking attempts = %d, want 1", got)
	}
	_ = o
	if srv.Count("Calendario_Avisar") != 1 {
		t.Errorf("waitlist calls = %d, want 1", srv.Count("Calendario_Avisar"))
	}
}

// Without the waitlist option it must fail rather than silently sign up.
func TestChaseWithoutWaitlistFails(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday, Capacity: 12, Booked: 12})
	srv.RejectBookings("La clase está completa")

	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(false)}, fastOptions())

	if results[0].Outcome != race.OutcomeFailed {
		t.Fatalf("outcome = %v", results[0].Outcome)
	}
	if !errors.Is(results[0].Err, wodbuster.ErrClassFull) {
		t.Errorf("err = %v, want ErrClassFull", results[0].Err)
	}
	if srv.Count("Calendario_Avisar") != 0 {
		t.Error("joined the waiting list without being asked to")
	}
}

// A dry run must resolve everything and touch nothing.
func TestChaseDryRunNeverBooks(t *testing.T) {
	srv := wodbustertest.New(t)
	id := srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday})

	o := fastOptions()
	o.DryRun = true
	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, o)

	if results[0].Outcome != race.OutcomeDryRun {
		t.Fatalf("outcome = %v", results[0].Outcome)
	}
	if srv.ClassOf(results[0].Class.ID) != id {
		t.Error("a dry run should still resolve the class id")
	}
	if srv.Count("Calendario_Inscribir") != 0 {
		t.Error("the dry run called the booking handler")
	}
}

// Already in: success, and no pointless booking call.
func TestChaseAlreadyBooked(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday, State: "Borrable", Booked: 5})

	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, fastOptions())

	if results[0].Outcome != race.OutcomeAlreadyBooked {
		t.Fatalf("outcome = %v, err = %v", results[0].Outcome, results[0].Err)
	}
	if srv.Count("Calendario_Inscribir") != 0 {
		t.Error("tried to book a class it was already in")
	}
}

// A plan that does not cover the class is not a retryable condition.
func TestChaseNotIncludedStopsImmediately(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday, State: "NoTarifa"})

	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, fastOptions())

	if results[0].Outcome != race.OutcomeFailed {
		t.Fatalf("outcome = %v", results[0].Outcome)
	}
	if !errors.Is(results[0].Err, wodbuster.ErrNotIncluded) {
		t.Errorf("err = %v", results[0].Err)
	}
	if srv.Count("Calendario_Inscribir") != 0 {
		t.Error("should not have tried to book")
	}
}

// Several goals go in parallel, not one after another.
func TestChaseRunsGoalsConcurrently(t *testing.T) {
	srv := wodbustertest.New(t)
	wed := wodbuster.NewDate(2026, time.September, 2)
	fri := wodbuster.NewDate(2026, time.September, 4)
	for _, d := range []wodbuster.Date{monday, wed, fri} {
		srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: d, Capacity: 12})
	}
	srv.PublishAfter(200 * time.Millisecond)

	goals := []race.Goal{
		{Target: wodbuster.Target{Date: monday, Start: at7, Name: "Wod"}},
		{Target: wodbuster.Target{Date: wed, Start: at7, Name: "Wod"}},
		{Target: wodbuster.Target{Date: fri, Start: at7, Name: "Wod"}},
	}

	start := time.Now()
	results := race.Chase(context.Background(), client(t, srv), goals, fastOptions())
	elapsed := time.Since(start)

	for i, r := range results {
		if r.Outcome != race.OutcomeBooked {
			t.Errorf("goal %d: outcome = %v, err = %v", i, r.Outcome, r.Err)
		}
	}
	// Sequentially this would be at least three publication waits.
	if elapsed > 500*time.Millisecond {
		t.Errorf("goals look sequential: %v", elapsed)
	}
}

// Results must line up with the goals that produced them.
func TestChaseKeepsResultOrder(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday})
	srv.AddClass(wodbustertest.Class{Name: "Open box", Start: "08:00", Date: monday})

	goals := []race.Goal{
		{Target: wodbuster.Target{Date: monday, Start: wodbuster.TimeOfDay{Hour: 8}, Name: "Open box"}},
		{Target: wodbuster.Target{Date: monday, Start: at7, Name: "Wod"}},
	}
	results := race.Chase(context.Background(), client(t, srv), goals, fastOptions())

	if results[0].Goal.Name != "Open box" || results[1].Goal.Name != "Wod" {
		t.Errorf("results out of order: %q, %q", results[0].Goal.Name, results[1].Goal.Name)
	}
}

func TestChaseGivesUpWhenNothingPublishes(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday})
	srv.PublishAfter(time.Hour)

	o := fastOptions()
	o.GiveUpAfter = 200 * time.Millisecond
	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, o)

	if !errors.Is(results[0].Err, race.ErrNeverPublished) {
		t.Errorf("err = %v, want ErrNeverPublished", results[0].Err)
	}
}

func TestChaseStopsOnCancel(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday})
	srv.PublishAfter(time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()

	done := make(chan []race.Result, 1)
	go func() { done <- race.Chase(ctx, client(t, srv), []race.Goal{goal(true)}, fastOptions()) }()

	select {
	case results := <-done:
		if results[0].Err == nil {
			t.Error("expected the cancellation to surface as an error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Chase ignored the cancelled context")
	}
}

// An expired session must abort rather than burn the whole window retrying.
func TestChaseAbortsOnExpiredSession(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday})
	srv.ExpireSession(true)

	o := fastOptions()
	o.GiveUpAfter = 5 * time.Second

	start := time.Now()
	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, o)

	if !errors.Is(results[0].Err, wodbuster.ErrSessionExpired) {
		t.Fatalf("err = %v", results[0].Err)
	}
	if time.Since(start) > time.Second {
		t.Error("kept polling after the session was rejected")
	}
}

// A Cloudflare challenge is not a lost session: the chase keeps going, at the
// backoff's pace rather than PollEvery's, and books once the challenge lifts.
func TestChaseBacksOffThroughAChallenge(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday, Capacity: 12})
	srv.Challenge(true)

	o := fastOptions()
	o.ChallengeBackoff = 200 * time.Millisecond

	done := make(chan []race.Result, 1)
	go func() { done <- race.Chase(context.Background(), client(t, srv), []race.Goal{goal(false)}, o) }()

	time.Sleep(500 * time.Millisecond)
	challenged := srv.Count("LoadClass")
	srv.Challenge(false)
	results := <-done

	if results[0].Outcome != race.OutcomeBooked {
		t.Fatalf("outcome = %v, err = %v", results[0].Outcome, results[0].Err)
	}
	// 500ms at a 200ms backoff is three polls; at PollEvery it would be 25.
	if challenged > 4 {
		t.Errorf("polled %d times through the challenge; the backoff was not applied", challenged)
	}
}

func TestOpensAtUsesTheServerCountdown(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday})
	srv.PublishAfter(30 * time.Minute)

	at, err := race.OpensAt(context.Background(), client(t, srv), monday, wodbuster.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(at); d < 29*time.Minute || d > 30*time.Minute+time.Second {
		t.Errorf("OpensAt says %v from now, want about 30 minutes", d)
	}
}

func TestOpensAtOnPublishedDay(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday})

	_, err := race.OpensAt(context.Background(), client(t, srv), monday, nil)
	if !errors.Is(err, race.ErrAlreadyPublished) {
		t.Errorf("err = %v, want ErrAlreadyPublished", err)
	}
}

func TestWaitUntilRespectsTheHeadStart(t *testing.T) {
	o := fastOptions()
	o.StartBefore = 150 * time.Millisecond
	target := time.Now().Add(300 * time.Millisecond)

	start := time.Now()
	if err := race.WaitUntil(context.Background(), target, o); err != nil {
		t.Fatal(err)
	}
	waited := time.Since(start)
	if waited > 220*time.Millisecond {
		t.Errorf("waited %v; should have returned a head start early", waited)
	}
}

// The policy the gym's opening actually calls for: a refusal that is not "the
// class is full" means somebody else was quicker on that request, not that the
// place is gone. Keep asking.
func TestChaseKeepsTryingUntilItGetsIn(t *testing.T) {
	srv := wodbustertest.New(t)
	id := srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday, Capacity: 12})
	srv.RejectNextBookings(6, "Inténtalo de nuevo")

	o := fastOptions()
	o.Attempts = 0 // no cap: keep going until it works or time runs out
	o.RetryEvery = 5 * time.Millisecond
	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, o)

	if results[0].Outcome != race.OutcomeBooked {
		t.Fatalf("outcome = %v, err = %v", results[0].Outcome, results[0].Err)
	}
	if got := srv.Count("Calendario_Inscribir"); got != 7 {
		t.Errorf("booking attempts = %d, want 7 (6 refusals then the one that worked)", got)
	}
	if srv.BookedCount(id) != 1 {
		t.Errorf("booked = %d, want 1", srv.BookedCount(id))
	}
}

// ...but once the places are gone, retrying is pointless and the waiting list
// is the whole remaining plan. The class fills up mid-race here, so the only
// way to notice is the status read.
func TestChaseWaitlistsWhenTheClassFillsUpMidRace(t *testing.T) {
	srv := wodbustertest.New(t)
	id := srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday, Capacity: 12})
	srv.RejectNextBookings(100, "Inténtalo de nuevo")

	o := fastOptions()
	o.Attempts = 0
	o.RetryEvery = 5 * time.Millisecond
	o.StatusEvery = 20 * time.Millisecond
	o.GiveUpAfter = 2 * time.Second

	go func() {
		time.Sleep(60 * time.Millisecond)
		srv.FillClass(id)
	}()

	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, o)

	if results[0].Outcome != race.OutcomeWaitlisted {
		t.Fatalf("outcome = %v, err = %v", results[0].Outcome, results[0].Err)
	}
	if srv.Count("Calendario_Avisar") != 1 {
		t.Errorf("waitlist calls = %d, want 1", srv.Count("Calendario_Avisar"))
	}
}

// A booking that lands while its answer goes missing must not turn into a
// failure: the next status read sees the class booked and takes it.
func TestChaseNoticesABookingThatLandedSilently(t *testing.T) {
	srv := wodbustertest.New(t)
	id := srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday, Capacity: 12})
	srv.RejectNextBookings(100, "Inténtalo de nuevo")

	o := fastOptions()
	o.Attempts = 0
	o.RetryEvery = 5 * time.Millisecond
	o.StatusEvery = 20 * time.Millisecond
	o.GiveUpAfter = 2 * time.Second

	go func() {
		time.Sleep(60 * time.Millisecond)
		srv.MarkBooked(id)
	}()

	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, o)

	if results[0].Outcome != race.OutcomeAlreadyBooked {
		t.Fatalf("outcome = %v, err = %v", results[0].Outcome, results[0].Err)
	}
}

// The cap still exists for callers who want one.
func TestChaseRespectsAnAttemptLimit(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday, Capacity: 12})
	srv.RejectBookings("Inténtalo de nuevo")

	o := fastOptions()
	o.Attempts = 4
	o.RetryEvery = 5 * time.Millisecond
	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(false)}, o)

	if results[0].Outcome != race.OutcomeFailed {
		t.Fatalf("outcome = %v", results[0].Outcome)
	}
	if got := srv.Count("Calendario_Inscribir"); got != 4 {
		t.Errorf("booking attempts = %d, want 4", got)
	}
}

// WodBuster takes one booking per athlete at a time, so the order of the calls
// decides which class gets the first slot. It follows Priority, not the order
// the goals were given or the order they happened to resolve in.
func TestChaseBooksInPriorityOrder(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.Delay(30 * time.Millisecond)
	week := []wodbuster.Date{monday, // Monday to Friday
		wodbuster.NewDate(2026, time.September, 1), wodbuster.NewDate(2026, time.September, 2),
		wodbuster.NewDate(2026, time.September, 3), wodbuster.NewDate(2026, time.September, 4)}
	ids := make(map[int64]int) // class id -> weekday index
	for i := range week {
		ids[srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: week[i]})] = i
	}
	srv.PublishAfter(100 * time.Millisecond)

	var goals []race.Goal
	for _, day := range []int{4, 0, 2, 1, 3} { // Fri, Mon, Wed, Tue, Thu
		goals = append(goals, race.Goal{
			Target:   wodbuster.Target{Date: week[day], Start: at7, Name: "Wod"},
			Priority: day,
		})
	}
	results := race.Chase(context.Background(), client(t, srv), goals, fastOptions())

	for i, r := range results {
		if r.Outcome != race.OutcomeBooked {
			t.Fatalf("goal %d: outcome = %v, err = %v", i, r.Outcome, r.Err)
		}
	}
	var order []int
	for _, r := range srv.Requests() {
		if r.Handler == "Calendario_Inscribir" {
			order = append(order, ids[r.ClassID])
		}
	}
	if fmt.Sprint(order) != "[0 1 2 3 4]" {
		t.Errorf("booked weekdays in order %v, want Monday to Friday", order)
	}
	if n := srv.MaxConcurrent("Calendario_Inscribir"); n != 1 {
		t.Errorf("%d bookings overlapped", n)
	}
}

// A goal that cannot find its class must not hold the others at the barrier.
func TestChaseDoesNotWaitForAGoalThatCannotResolve(t *testing.T) {
	srv := wodbustertest.New(t)
	tue := wodbuster.NewDate(2026, time.September, 1)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday})
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: tue})

	opts := fastOptions()
	opts.ResolveWait = 2 * time.Second
	goals := []race.Goal{
		{Target: wodbuster.Target{Date: monday, Start: at7, Name: "Open"}, Priority: 0},
		{Target: wodbuster.Target{Date: tue, Start: at7, Name: "Wod"}, Priority: 1},
	}
	start := time.Now()
	results := race.Chase(context.Background(), client(t, srv), goals, opts)

	if !errors.Is(results[0].Err, wodbuster.ErrClassNotFound) {
		t.Errorf("monday: err = %v, want class not found", results[0].Err)
	}
	if results[1].Outcome != race.OutcomeBooked {
		t.Errorf("tuesday: outcome = %v, err = %v", results[1].Outcome, results[1].Err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("tuesday waited out the resolve cap: %v", took)
	}
}

// Already on the list for a full class (firespain, Mon 21/12 07:00 Wod): that
// is the outcome. Booking would be refused and joining again is pointless.
func TestChaseAlreadyOnWaitlistLeavesItAlone(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday,
		Capacity: 12, Booked: 12, OnWaitlist: true})

	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, fastOptions())

	if results[0].Outcome != race.OutcomeWaitlisted {
		t.Fatalf("outcome = %v, err = %v", results[0].Outcome, results[0].Err)
	}
	if n := srv.Count("Calendario_Inscribir") + srv.Count("Calendario_Avisar"); n != 0 {
		t.Errorf("made %d booking calls for a class it was already waiting on", n)
	}
}

// On the list, but a place has come free: take it.
func TestChaseOnWaitlistWithAFreePlaceBooks(t *testing.T) {
	srv := wodbustertest.New(t)
	id := srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: monday,
		Capacity: 12, Booked: 11, OnWaitlist: true})

	results := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, fastOptions())

	if results[0].Outcome != race.OutcomeBooked {
		t.Fatalf("outcome = %v, err = %v", results[0].Outcome, results[0].Err)
	}
	if got := srv.BookedCount(id); got != 12 {
		t.Errorf("booked = %d, want 12", got)
	}
}

// The box publishes a week at once. Monday empty while Tuesday is out means
// the box is closed on Monday, not that the bot failed.
func TestChaseEmptyDayInAPublishedWeekIsNoClasses(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: wodbuster.NewDate(2026, time.September, 1)})

	o := fastOptions()
	o.GiveUpAfter = 200 * time.Millisecond
	r := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, o)[0]

	if !errors.Is(r.Err, race.ErrNoClasses) {
		t.Fatalf("err = %v, want ErrNoClasses", r.Err)
	}
	if errors.Is(r.Err, race.ErrNeverPublished) {
		t.Error("a closed day must not also count as never published")
	}
}

// The same empty Monday with nothing else in its week out: the box is late,
// which is a real failure and must not be excused as a holiday.
func TestChaseEmptyWeekIsNeverPublished(t *testing.T) {
	srv := wodbustertest.New(t)
	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Date: wodbuster.NewDate(2026, time.September, 7)})

	o := fastOptions()
	o.GiveUpAfter = 200 * time.Millisecond
	r := race.Chase(context.Background(), client(t, srv), []race.Goal{goal(true)}, o)[0]

	if !errors.Is(r.Err, race.ErrNeverPublished) || errors.Is(r.Err, race.ErrNoClasses) {
		t.Fatalf("err = %v, want ErrNeverPublished only", r.Err)
	}
}
