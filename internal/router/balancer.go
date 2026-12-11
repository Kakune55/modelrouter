package router

import (
	"hash/fnv"
	"math/rand"
	"sync"
	"sync/atomic"

	"modelrouter/internal/config"
)

type Balancer interface {
	Order(clientIP string) []int
}

func newBalancer(strategy string, input []int) Balancer {
	switch strategy {
	case config.StrategyRandom:
		return &randomBalancer{input: input}
	case config.StrategyWeightedRoundRobin:
		return newWeightedRoundRobinBalancer(input)
	case config.StrategyWeightedRandom:
		return newWeightedRandomBalancer(input)
	case config.StrategyIPHash:
		return &ipHashBalancer{input: input}
	case config.StrategyFirstAvailable:
		return &firstBalancer{input: input}
	default:
		return &roundRobinBalancer{input: input}
	}
}

type roundRobinBalancer struct {
	next  atomic.Uint64
	input []int
}

func (b *roundRobinBalancer) Order(_ string) []int {
	order := make([]int, 0, len(b.input))
	if len(b.input) == 0 {
		return order
	}
	idx := int((b.next.Add(1) - 1) % uint64(len(b.input)))
	for i := range b.input {
		order = append(order, (idx+i)%len(b.input))
	}
	return order
}

type randomBalancer struct {
	mu    sync.Mutex
	rng   *rand.Rand
	input []int
}

func (b *randomBalancer) Order(_ string) []int {
	order := make([]int, len(b.input))
	for i := range b.input {
		order[i] = i
	}
	if len(order) == 0 {
		return order
	}
	b.mu.Lock()
	if b.rng == nil {
		b.rng = rand.New(rand.NewSource(rand.Int63()))
	}
	b.rng.Shuffle(len(order), func(i, j int) {
		order[i], order[j] = order[j], order[i]
	})
	b.mu.Unlock()
	return order
}

type weightedRoundRobinBalancer struct {
	mu      sync.Mutex
	input   []int
	weights []int
	current []int
	total   int
}

func newWeightedRoundRobinBalancer(input []int) Balancer {
	weights, total := endpointWeights(input)
	return &weightedRoundRobinBalancer{
		input:   input,
		weights: weights,
		current: make([]int, len(input)),
		total:   total,
	}
}

func (b *weightedRoundRobinBalancer) Order(_ string) []int {
	if len(b.input) == 0 {
		return nil
	}
	b.mu.Lock()
	best := 0
	for i, weight := range b.weights {
		b.current[i] += weight
		if b.current[i] > b.current[best] {
			best = i
		}
	}
	b.current[best] -= b.total
	b.mu.Unlock()

	return orderStartingAt(len(b.input), best)
}

type weightedRandomBalancer struct {
	mu      sync.Mutex
	rng     *rand.Rand
	input   []int
	weights []int
	total   int
}

func newWeightedRandomBalancer(input []int) Balancer {
	weights, total := endpointWeights(input)
	return &weightedRandomBalancer{
		input:   input,
		weights: weights,
		total:   total,
	}
}

func (b *weightedRandomBalancer) Order(_ string) []int {
	if len(b.input) == 0 {
		return nil
	}
	b.mu.Lock()
	if b.rng == nil {
		b.rng = rand.New(rand.NewSource(rand.Int63()))
	}
	remaining := b.rng.Intn(b.total)
	best := 0
	for i, weight := range b.weights {
		remaining -= weight
		if remaining < 0 {
			best = i
			break
		}
	}
	order := orderStartingAt(len(b.input), best)
	if len(order) > 2 {
		tail := order[1:]
		b.rng.Shuffle(len(tail), func(i, j int) {
			tail[i], tail[j] = tail[j], tail[i]
		})
	}
	b.mu.Unlock()
	return order
}

func endpointWeights(input []int) ([]int, int) {
	weights := make([]int, len(input))
	total := 0
	for i, endpoint := range input {
		weight := endpoint
		if weight <= 0 {
			weight = 1
		}
		weights[i] = weight
		total += weight
	}
	return weights, total
}

func orderStartingAt(length int, start int) []int {
	order := make([]int, 0, length)
	if length == 0 {
		return order
	}
	for i := range length {
		order = append(order, (start+i)%length)
	}
	return order
}

type ipHashBalancer struct {
	input []int
}

func (b *ipHashBalancer) Order(clientIP string) []int {
	order := make([]int, 0, len(b.input))
	if len(b.input) == 0 {
		return order
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(clientIP))
	idx := int(uint64(h.Sum32()) % uint64(len(b.input)))
	for i := range b.input {
		order = append(order, (idx+i)%len(b.input))
	}
	return order
}

type firstBalancer struct {
	input []int
}

func (b *firstBalancer) Order(_ string) []int {
	order := make([]int, 0, len(b.input))
	for i := range b.input {
		order = append(order, i)
	}
	return order
}
