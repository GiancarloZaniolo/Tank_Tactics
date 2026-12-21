package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"time"
)

const dayLength = 24 * time.Hour
const maxRange = 5

type Settings struct {
	BoardSize int    `json:"boardSize"`
	Rollover  string `json:"rollover"`
}

func (s *Settings) defaults() {
	if s.BoardSize == 0 {
		s.BoardSize = 15
	}
	if s.Rollover == "" {
		s.Rollover = "22:00"
	}
}

func (s Settings) valid() bool {
	_, err := time.Parse("15:04", s.Rollover)
	return s.BoardSize >= 5 && s.BoardSize <= 30 && len(s.Rollover) == 5 && err == nil
}

const matchStartedEvent = "Match started."

type Event struct {
	ID   int       `json:"id"`
	Text string    `json:"text"`
	Time time.Time `json:"time"`
}

type Tank struct {
	Appearance Appearance `json:"appearance"`

	ID     string  `json:"id"`
	Name   string  `json:"name"`
	X      int     `json:"x"`
	Y      int     `json:"y"`
	Alive  bool    `json:"alive"`
	AP     string  `json:"ap"`
	Health int     `json:"health"`
	Range  int     `json:"range"`
	Events []Event `json:"events"`
}

type Order struct {
	Code      string `json:"code"`
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	X         int    `json:"x"`
	Y         int    `json:"y"`
	TargetID  string `json:"targetId"`
	BallotDay int64  `json:"ballotDay,omitempty"`
}

type Result struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

type Receipt struct {
	Order  Order  `json:"order"`
	Result Result `json:"result"`
}

type Ballot struct {
	Day int64 `json:"day"`
	// Each key is an eligible juror. An empty value means no selection.
	Votes map[string]string `json:"votes"`
}

// ClosedBallot keeps the final roster and choices, not intermediate edits.
// A target who is also a juror in this ballot was eliminated before close.
type ClosedBallot struct {
	Ballot
	ClosedDay int64          `json:"closedDay"`
	Awards    map[string]int `json:"awards"`
}

type Match struct {
	Settings
	Code         string  `json:"code"`
	Name         string  `json:"name"`
	HostID       string  `json:"hostId"`
	Status       string  `json:"status"`
	Size         int     `json:"size"`
	Players      []*Tank `json:"players"`
	PublicEvents []Event `json:"publicEvents"`
	// Full attribution is persisted, never returned through views.
	Audit           []Event            `json:"audit"`
	Receipts        map[string]Receipt `json:"receipts"`
	StartedAt       time.Time          `json:"startedAt,omitzero"`
	DebugTimeOffset time.Duration      `json:"debugTimeOffset,omitempty"`
	Ballot          *Ballot            `json:"ballot,omitempty"`
	JuryHistory     []ClosedBallot     `json:"juryHistory,omitempty"`
	Day             int64              `json:"day"`
	WinnerID        string             `json:"winnerId"`
}

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("cryptographic randomness unavailable")
	}
	return hex.EncodeToString(b)
}

func (m *Match) player(id string) *Tank {
	for _, p := range m.Players {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func addAP(p *Tank, delta int64) {
	n, ok := new(big.Int).SetString(p.AP, 10)
	if !ok || n.Sign() < 0 {
		panic("invalid persisted AP")
	}
	n.Add(n, big.NewInt(delta))
	if n.Sign() < 0 {
		panic("negative AP invariant")
	}
	p.AP = n.String()
}

func canPay(p *Tank, cost int64) bool {
	n, ok := new(big.Int).SetString(p.AP, 10)
	return ok && n.Cmp(big.NewInt(cost)) >= 0
}

func emit(events *[]Event, text string, now time.Time) {
	*events = append(*events, Event{ID: len(*events) + 1, Text: text, Time: now.UTC()})
}

func (m *Match) dayAt(now time.Time) int64 {
	return int64(max(0, now.Sub(m.boundary(0))) / dayLength)
}

func (m *Match) boundary(day int64) time.Time {
	anchor := m.StartedAt // Existing matches without settings keep their original schedule.
	if m.Rollover != "" {
		clock, _ := time.Parse("15:04", m.Rollover)
		y, month, d := m.StartedAt.UTC().Date()
		anchor = time.Date(y, month, d, clock.Hour(), clock.Minute(), 0, 0, time.UTC)
		if anchor.After(m.StartedAt) {
			anchor = anchor.Add(-dayLength)
		}
	}
	return anchor.Add(time.Duration(day)*dayLength - m.DebugTimeOffset)
}

func (m *Match) boundaryDue(now time.Time) bool {
	return (m.Status == "active" || m.Status == "paused") && m.dayAt(now) > m.Day
}

func (m *Match) advance(now time.Time) bool {
	if !m.boundaryDue(now) {
		return false
	}
	due := m.dayAt(now)
	if m.Status == "paused" {
		m.Day = due
		return true
	}
	for m.Day < due {
		m.advanceDay(m.boundary(m.Day + 1))
	}
	return true
}

func (m *Match) advanceDay(at time.Time) {
	m.Day++
	m.closeBallot(at)
	for _, p := range m.Players {
		if p.Alive {
			addAP(p, 1)
			emit(&p.Events, fmt.Sprintf("Day %d income: +1 AP", m.Day), at)
		}
	}
	m.openBallot()
}

func (m *Match) openBallot() {
	m.Ballot = &Ballot{Day: m.Day, Votes: make(map[string]string)}
	for _, p := range m.Players {
		if !p.Alive {
			m.Ballot.Votes[p.ID] = ""
		}
	}
}

func (m *Match) closeBallot(now time.Time) {
	if m.Ballot == nil || len(m.Ballot.Votes) == 0 {
		return
	}
	// openBallot replaces the entire map; closed votes are immutable.
	closed := ClosedBallot{Ballot: *m.Ballot, ClosedDay: m.Day, Awards: make(map[string]int)}
	tallies := make(map[string]int)
	for _, targetID := range m.Ballot.Votes {
		if targetID != "" {
			tallies[targetID]++
		}
	}
	for _, p := range m.Players {
		if bonus := tallies[p.ID] / 3; p.Alive && bonus > 0 {
			closed.Awards[p.ID] = bonus
			addAP(p, int64(bonus))
			emit(&p.Events, fmt.Sprintf("Jury award: +%d AP", bonus), now)
		}
	}
	m.JuryHistory = append(m.JuryHistory, closed)
}

func (m *Match) start(now time.Time) Result {
	settings := m.Settings
	settings.defaults()
	return m.startWithSettings(now, settings)
}

func (m *Match) startWithSettings(now time.Time, settings Settings) Result {
	if m.Status != "lobby" {
		return Result{Message: "Match is not in the lobby."}
	}
	if len(m.Players) < 2 || len(m.Players) > 32 {
		return Result{Message: "Start requires 2–32 players."}
	}
	if !settings.valid() {
		return Result{Message: "Board side must be 5–30 and rollover must be HH:MM UTC."}
	}
	if len(m.Players) > settings.BoardSize*settings.BoardSize {
		return Result{Message: "Choose a larger board to fit all players."}
	}
	m.Settings = settings
	m.Size = m.BoardSize
	cells := make([]int, m.Size*m.Size)
	for i := range cells {
		cells[i] = i
	}
	// Partial Fisher–Yates with cryptographic uniform draws.
	for i, p := range m.Players {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(cells)-i)))
		if err != nil {
			panic("cryptographic randomness unavailable")
		}
		j := i + int(n.Int64())
		cells[i], cells[j] = cells[j], cells[i]
		p.X, p.Y = cells[i]%m.Size, cells[i]/m.Size
		p.Alive, p.Health, p.Range, p.AP = true, 3, 3, "0"
	}
	m.Status = "active"
	m.StartedAt = now.UTC()
	m.Day = 0
	m.openBallot()
	emit(&m.PublicEvents, matchStartedEvent, now)
	return Result{OK: true, Message: "Match started."}
}

func distance(x, y int, p *Tank) int {
	dx, dy := x-p.X, y-p.Y
	if dx < 0 {
		dx = -dx
	}
	if dy < 0 {
		dy = -dy
	}
	return dx + dy
}

func (m *Match) eliminate(p *Tank, attacker *Tank, now time.Time) {
	p.Alive = false
	p.Health = 0
	p.AP = "0"
	if m.Ballot != nil {
		m.Ballot.Votes[p.ID] = ""
	}
	text := p.Name + " resigned."
	if attacker != nil {
		text = p.Name + " was eliminated. Last blow: " + attacker.Name + "."
	}
	emit(&m.PublicEvents, text, now)
	var survivor *Tank
	living := 0
	for _, other := range m.Players {
		if other.Alive {
			living++
			survivor = other
		}
	}
	if living == 1 {
		m.Ballot = nil
		m.Status = "finished"
		m.WinnerID = survivor.ID
		m.discardAP(now)
		emit(&m.PublicEvents, survivor.Name+" wins!", now)
	}
}

func (m *Match) discardAP(now time.Time) {
	for _, p := range m.Players {
		if p.AP != "0" {
			emit(&p.Events, "Match ended; remaining AP discarded.", now)
			p.AP = "0"
		}
	}
}

func (m *Match) act(playerID string, o Order, now time.Time) Result {
	key := playerID + ":" + o.ID
	if receipt, ok := m.Receipts[key]; ok {
		if receipt.Order != o {
			return Result{Message: "Request identifier was already used with different contents."}
		}
		return receipt.Result
	}
	result := m.apply(playerID, o, now)
	m.Receipts[key] = Receipt{Order: o, Result: result}
	return result
}

func (m *Match) apply(playerID string, o Order, now time.Time) Result {
	fail := func(text string) Result { return Result{Message: text} }
	if m.Status != "active" {
		return fail("Match is not active.")
	}
	p := m.player(playerID)
	if o.Kind == "vote" {
		return m.vote(p, o)
	}
	if p == nil || !p.Alive {
		return fail("Your tank is not living.")
	}
	cost := int64(1)
	switch o.Kind {
	case "upgrade":
		cost = 2
	case "resign":
		cost = 0
	case "move", "shoot", "transfer":
	default:
		return fail("Unknown action.")
	}
	if !canPay(p, cost) {
		return fail("Insufficient AP.")
	}
	var target *Tank
	if o.Kind == "shoot" || o.Kind == "transfer" {
		target = m.player(o.TargetID)
		if target == nil || !target.Alive || target == p {
			return fail("Choose another living tank in this match.")
		}
		if distance(p.X, p.Y, target) > p.Range {
			return fail("Target is outside your range.")
		}
	}
	switch o.Kind {
	case "move":
		// Bounds are checked first, avoiding overflow from arbitrary client coordinates.
		if o.X < 0 || o.Y < 0 || o.X >= m.Size || o.Y >= m.Size || distance(o.X, o.Y, p) != 1 {
			return fail("Choose an orthogonally adjacent board cell.")
		}
		for _, other := range m.Players {
			if other.Alive && other.X == o.X && other.Y == o.Y {
				return fail("Destination is occupied.")
			}
		}
		oldX, oldY := p.X, p.Y
		p.X, p.Y = o.X, o.Y
		addAP(p, -cost)
		text := fmt.Sprintf("%s moved (%d, %d) → (%d, %d).", p.Name, oldX, oldY, p.X, p.Y)
		emit(&m.PublicEvents, text, now)
		emit(&p.Events, "Moved: −1 AP", now)
		emit(&m.Audit, text, now)
	case "upgrade":
		if p.Range >= maxRange {
			return fail("Range is already at its maximum.")
		}
		addAP(p, -cost)
		p.Range++
		emit(&p.Events, fmt.Sprintf("Range upgraded to %d: −2 AP", p.Range), now)
		emit(&m.Audit, p.Name+" upgraded range.", now)
	case "transfer":
		addAP(p, -1)
		addAP(target, 1)
		emit(&p.Events, "Transferred 1 AP to "+target.Name+".", now)
		emit(&target.Events, "Received 1 AP from "+p.Name+".", now)
		emit(&m.Audit, p.Name+" transferred 1 AP to "+target.Name+".", now)
	case "shoot":
		addAP(p, -1)
		target.Health--
		emit(&p.Events, "Shot "+target.Name+": −1 AP", now)
		emit(&target.Events, "You took 1 damage.", now)
		emit(&m.Audit, p.Name+" shot "+target.Name+".", now)
		if target.Health == 0 {
			m.eliminate(target, p, now)
		}
	case "resign":
		emit(&p.Events, "You resigned; remaining AP discarded.", now)
		emit(&m.Audit, p.Name+" resigned.", now)
		m.eliminate(p, nil, now)
	}
	return Result{OK: true, Message: "Order completed."}
}

func (m *Match) vote(p *Tank, o Order) Result {
	if p == nil || p.Alive || m.Ballot == nil {
		return Result{Message: "You are not eligible for the current jury ballot."}
	}
	if _, eligible := m.Ballot.Votes[p.ID]; !eligible {
		return Result{Message: "You are not eligible for the current jury ballot."}
	}
	if o.BallotDay != m.Ballot.Day {
		return Result{Message: "That jury ballot is no longer open."}
	}
	if o.TargetID != "" {
		target := m.player(o.TargetID)
		if target == nil || !target.Alive {
			return Result{Message: "Choose a living tank in this match."}
		}
	}
	m.Ballot.Votes[p.ID] = o.TargetID
	if o.TargetID == "" {
		return Result{OK: true, Message: "Jury vote withdrawn."}
	}
	return Result{OK: true, Message: "Jury vote saved."}
}

type PublicTank struct {
	Appearance Appearance `json:"appearance"`

	ID    string `json:"id"`
	Name  string `json:"name"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
	Alive bool   `json:"alive"`
}

type OwnTank struct {
	PublicTank
	Health int    `json:"health"`
	AP     string `json:"ap"`
	Range  int    `json:"range"`
}

type View struct {
	Settings
	RecommendedSide  int          `json:"recommendedSide,omitempty"`
	Preparing        bool         `json:"preparing,omitempty"`
	Code             string       `json:"code"`
	Name             string       `json:"name"`
	Status           string       `json:"status"`
	HostID           string       `json:"hostId"`
	Size             int          `json:"size"`
	Day              int64        `json:"day"`
	RemainingSeconds int64        `json:"remainingSeconds"`
	NextBoundary     *time.Time   `json:"nextBoundary,omitempty"`
	Players          []PublicTank `json:"players"`
	You              *OwnTank     `json:"you,omitempty"`
	PublicEvents     []Event      `json:"publicEvents"`
	PrivateEvents    []Event      `json:"privateEvents"`
	WinnerID         string       `json:"winnerId"`
	Jury             *JuryView    `json:"jury,omitempty"`
	CanSkipDay       bool         `json:"canSkipDay,omitempty"`

	JuryHistory []ClosedBallot `json:"juryHistory,omitempty"`
}

type JuryView struct {
	Day   int64      `json:"day"`
	Votes []JuryVote `json:"votes"`
}

type JuryVote struct {
	JurorID  string `json:"jurorId"`
	TargetID string `json:"targetId"`
}

func (m *Match) view(playerID string, now time.Time) View {
	v := View{Code: m.Code, Name: m.Name, Status: m.Status, HostID: m.HostID, Size: m.Size, Day: m.Day, WinnerID: m.WinnerID, Players: []PublicTank{}, PublicEvents: m.PublicEvents, PrivateEvents: []Event{}}
	v.Settings = m.Settings
	if m.Status == "lobby" && playerID == m.HostID {
		// The recorded game had 14 players on 225 cells. Scale area, not side.
		// Show the minimum playable roster's suggestion while the host is alone.
		count := max(2, len(m.Players))
		v.RecommendedSide = int(math.Round(15 * math.Sqrt(float64(count)/14)))
	}
	v.Preparing = m.Day == 0 && m.Rollover != "" && (m.Status == "active" || m.Status == "paused")
	if v.PublicEvents == nil {
		v.PublicEvents = []Event{}
	}
	if m.Status == "active" || m.Status == "paused" {
		next := m.boundary(m.Day + 1).UTC()
		v.RemainingSeconds = int64(math.Ceil(max(0, next.Sub(now)).Seconds()))
		v.NextBoundary = &next
		if m.Ballot != nil {
			if _, eligible := m.Ballot.Votes[playerID]; eligible {
				v.JuryHistory = m.JuryHistory
				v.Jury = &JuryView{Day: m.Ballot.Day}
				for _, p := range m.Players {
					if target, ok := m.Ballot.Votes[p.ID]; ok {
						v.Jury.Votes = append(v.Jury.Votes, JuryVote{JurorID: p.ID, TargetID: target})
					}
				}
			}
		}
	}
	for _, p := range m.Players {
		public := PublicTank{ID: p.ID, Name: p.Name, X: p.X, Y: p.Y, Alive: p.Alive, Appearance: p.Appearance}
		v.Players = append(v.Players, public)
		if p.ID == playerID {
			v.You = &OwnTank{PublicTank: public, Health: p.Health, AP: p.AP, Range: p.Range}
			v.PrivateEvents = p.Events
			if v.PrivateEvents == nil {
				v.PrivateEvents = []Event{}
			}
		}
	}
	return v
}
