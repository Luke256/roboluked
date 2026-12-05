package markov

import (
	"fmt"
	"math/rand"
	"sync"
	"time"
)

const (
	dayDuration       = 24 * time.Hour
	SamplesPerChannel = 1000
)

// Observation represents a persisted message timestamp sample for a channel.
type Observation struct {
	ChannelID string
	CreatedAt time.Time
}

// TimeSampler maintains per-channel Gaussian KDE time-of-day distributions in memory.
type TimeSampler struct {
	mtx       sync.Mutex
	bandwidth time.Duration
	rng       *rand.Rand
	samples   map[string][]time.Duration
}

// NewTimeSampler constructs a TimeSampler with a 1-hour Gaussian kernel bandwidth.
func NewTimeSampler() *TimeSampler {
	return &TimeSampler{
		bandwidth: time.Hour,
		rng:       rand.New(rand.NewSource(time.Now().UnixNano())),
		samples:   make(map[string][]time.Duration),
	}
}

// Record adds a message timestamp sample to channelID's distribution.
func (s *TimeSampler) Record(channelID string, at time.Time) {
	at = at.UTC()
	sinceMidnight := time.Duration(at.Hour())*time.Hour +
		time.Duration(at.Minute())*time.Minute +
		time.Duration(at.Second())*time.Second +
		time.Duration(at.Nanosecond())

	s.mtx.Lock()
	channelSamples := append(s.samples[channelID], sinceMidnight)
	if len(channelSamples) > SamplesPerChannel {
		channelSamples = channelSamples[len(channelSamples)-SamplesPerChannel:]
	}
	s.samples[channelID] = channelSamples
	s.mtx.Unlock()
}

// Next samples a time of day from channelID's distribution (or uniform if empty)
// and returns the next occurrence strictly after now.
func (s *TimeSampler) Next(channelID string, now time.Time) time.Time {
	s.mtx.Lock()
	channelSamples := s.samples[channelID]
	var sampled time.Duration
	if len(channelSamples) == 0 {
		sampled = time.Duration(s.rng.Int63n(int64(dayDuration)))
	} else {
		sampled = channelSamples[s.rng.Intn(len(channelSamples))] +
			time.Duration(s.rng.NormFloat64()*float64(s.bandwidth))
	}
	s.mtx.Unlock()

	sampled = (sampled%dayDuration + dayDuration) % dayDuration
	now = now.UTC()
	next := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).Add(sampled)
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// TimeTracker pairs an in-memory TimeSampler with persistent SQLiteStore storage.
type TimeTracker struct {
	sampler *TimeSampler
	store   *SQLiteStore
}

// NewTimeTracker loads historical timestamp samples from store into memory.
func NewTimeTracker(store *SQLiteStore) (*TimeTracker, error) {
	sampler := NewTimeSampler()
	if store != nil {
		observations, err := store.GetAllObservations()
		if err != nil {
			return nil, fmt.Errorf("load message times: %w", err)
		}
		for _, obs := range observations {
			sampler.Record(obs.ChannelID, obs.CreatedAt)
		}
	}
	return &TimeTracker{sampler: sampler, store: store}, nil
}

// Record updates the in-memory KDE sampler and persists the observation.
func (t *TimeTracker) Record(messageID, channelID string, createdAt time.Time) error {
	t.sampler.Record(channelID, createdAt)
	if t.store != nil {
		if err := t.store.AddObservation(messageID, channelID, createdAt); err != nil {
			return fmt.Errorf("save message time: %w", err)
		}
	}
	return nil
}

// Next returns the next sampled posting time for channelID after now.
func (t *TimeTracker) Next(channelID string, now time.Time) time.Time {
	return t.sampler.Next(channelID, now)
}
