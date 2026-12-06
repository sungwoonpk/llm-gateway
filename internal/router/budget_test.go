package router

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestBudgetStartsFullAndSpendsDown(t *testing.T) {
	b := NewBudget(BudgetConfig{Ratio: 0.1, Max: 3})
	for i := 0; i < 3; i++ {
		if !b.TryRetry() {
			t.Fatalf("retry %d refused while the allowance was full", i)
		}
	}
	if b.TryRetry() {
		t.Fatal("a fourth retry should be refused")
	}
}

func TestBudgetEarnsRetriesFromTraffic(t *testing.T) {
	b := NewBudget(BudgetConfig{Ratio: 0.1, Max: 5})
	for b.TryRetry() {
	}
	for i := 0; i < 9; i++ {
		b.Deposit()
	}
	if b.TryRetry() {
		t.Fatalf("nine requests earn 0.9 of a retry, tokens = %v", b.Tokens())
	}
	b.Deposit() // the tenth
	if !b.TryRetry() {
		t.Fatalf("ten requests should earn one retry, tokens = %v", b.Tokens())
	}
}

func TestBudgetIsCapped(t *testing.T) {
	b := NewBudget(BudgetConfig{Ratio: 1, Max: 2})
	for i := 0; i < 1000; i++ {
		b.Deposit()
	}
	if b.Tokens() != 2 {
		t.Fatalf("tokens = %v", b.Tokens())
	}
}

func TestBudgetIsSafeUnderConcurrency(t *testing.T) {
	b := NewBudget(BudgetConfig{Ratio: 0.5, Max: 100})
	var granted atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				b.Deposit()
				if b.TryRetry() {
					granted.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	// 100 to start with plus 0.5 for each of 8000 deposits, at most.
	if granted.Load() > 100+4000 {
		t.Fatalf("%d retries granted from a budget worth at most %d", granted.Load(), 4100)
	}
}
