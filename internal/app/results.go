package app

import (
	"math/big"
	"sort"
)

// Everything here uses exact fractions, so a tie is a real tie and never an
// accident of rounding.

// ItemResult is an item's final standing.
type ItemResult struct {
	Item
	Couple   string
	Cards    int
	Eligible bool // enough scorecards to win
	Place    int  // 1 is best; 0 if not eligible
	Marks    [4]*big.Rat
	Total    *big.Rat // out of 5
}

// CoupleResult is a couple's total for everything they brought.
type CoupleResult struct {
	ID    int64
	Name  string
	Items []ItemResult
	Total *big.Rat // out of 15
	taste *big.Rat
	Place int // 0 if nothing they brought was scored
}

// Results is the outcome of the night, best first.
type Results struct {
	Cheeses []ItemResult
	Meats   []ItemResult
	Couples []CoupleResult
}

const minCards = 3

// cardsNeeded is how many scorecards an item needs to win: three, or everyone
// who could have scored it if that's fewer.
func cardsNeeded(couldScore int) int { return max(1, min(minCards, couldScore)) }

// Results works out the outcome. It doesn't check who is asking: see
// canSeeResults.
func (s *Store) Results() (Results, error) {
	items, err := s.Items()
	if err != nil {
		return Results{}, err
	}
	scores, err := collect(s.db, scanScore, scoreCols)
	if err != nil {
		return Results{}, err
	}
	guests, err := s.Guests()
	if err != nil {
		return Results{}, err
	}
	names, err := coupleNames(s.db)
	if err != nil {
		return Results{}, err
	}
	return tally(items, scores, guests, names), nil
}

func tally(items []Item, scores []Score, guests []Guest, names map[int64]string) Results {
	var res Results
	couples := map[int64]*CoupleResult{}
	for _, it := range items {
		r := ItemResult{Item: it, Couple: names[it.CoupleID], Total: new(big.Rat)}
		var sums [4]int64
		for _, sc := range scores {
			if sc.ItemID == it.ID {
				r.Cards++
				for k, m := range sc.Marks {
					sums[k] += int64(m)
				}
			}
		}
		for k := range sums {
			r.Marks[k] = big.NewRat(sums[k], int64(max(r.Cards, 1)))
			r.Total.Add(r.Total, r.Marks[k])
		}
		r.Total.Quo(r.Total, big.NewRat(4, 1))
		couldScore := 0
		for _, g := range guests {
			if g.CoupleID != it.CoupleID {
				couldScore++
			}
		}
		r.Eligible = r.Cards >= cardsNeeded(couldScore)
		if it.Meat() {
			res.Meats = append(res.Meats, r)
		} else {
			res.Cheeses = append(res.Cheeses, r)
		}
		c := couples[it.CoupleID]
		if c == nil {
			c = &CoupleResult{ID: it.CoupleID, Name: r.Couple, Total: new(big.Rat), taste: new(big.Rat)}
			couples[it.CoupleID] = c
		}
		c.Items = append(c.Items, r)
		c.Total.Add(c.Total, r.Total)
		c.taste.Add(c.taste, r.Marks[tasteIndex])
	}
	rankItems(res.Cheeses)
	rankItems(res.Meats)

	for _, c := range couples {
		sort.Slice(c.Items, func(a, b int) bool { return c.Items[a].Slot < c.Items[b].Slot })
		res.Couples = append(res.Couples, *c)
	}
	cmp := func(a, b CoupleResult) int {
		if d := b.Total.Cmp(a.Total); d != 0 {
			return d
		}
		return b.taste.Cmp(a.taste)
	}
	sort.Slice(res.Couples, func(i, j int) bool {
		a, b := res.Couples[i], res.Couples[j]
		if d := cmp(a, b); d != 0 {
			return d < 0
		}
		return a.Name < b.Name
	})
	for i := range res.Couples {
		switch {
		case res.Couples[i].Total.Sign() == 0:
		case i > 0 && cmp(res.Couples[i-1], res.Couples[i]) == 0:
			res.Couples[i].Place = res.Couples[i-1].Place
		default:
			res.Couples[i].Place = i + 1
		}
	}
	return res
}

// rankItems sorts best first: total, then taste. Items level on both share a
// place, and the next place is skipped, as in a race.
func rankItems(rs []ItemResult) {
	cmp := func(a, b ItemResult) int {
		if a.Eligible != b.Eligible {
			if a.Eligible {
				return -1
			}
			return 1
		}
		if d := b.Total.Cmp(a.Total); d != 0 {
			return d
		}
		return b.Marks[tasteIndex].Cmp(a.Marks[tasteIndex])
	}
	sort.SliceStable(rs, func(i, j int) bool { return cmp(rs[i], rs[j]) < 0 })
	for i := range rs {
		switch {
		case !rs[i].Eligible:
		case i > 0 && cmp(rs[i-1], rs[i]) == 0:
			rs[i].Place = rs[i-1].Place
		default:
			rs[i].Place = i + 1
		}
	}
}

// Bar is one labelled line on a slide.
type Bar struct {
	Label string
	Value string
	Width string // percentage
}

// Slide is one step of the reveal.
type Slide struct {
	Style string // colour scheme: blue, red or yellow
	Place string
	Names []string
	By    string
	Score string
	OutOf string
	Bars  []Bar
	Next  string // label of the button that leads here
}

var five = big.NewRat(5, 1)

func percent(v, of *big.Rat) string {
	f, _ := new(big.Rat).Quo(v, of).Float64()
	return big.NewFloat(f*100).Text('f', 2) + "%"
}

func itemSlide(style, place, next string, rs []ItemResult, rank int) (Slide, bool) {
	var won []ItemResult
	for _, r := range rs {
		if r.Place == rank {
			won = append(won, r)
		}
	}
	if len(won) == 0 {
		return Slide{}, false
	}
	s := Slide{Style: style, Place: place, Next: next, Score: won[0].Total.FloatString(2), OutOf: "out of 5"}
	if len(won) == 1 {
		s.Names, s.By = []string{won[0].Name}, "Brought by "+won[0].Couple
		for k, c := range Categories {
			s.Bars = append(s.Bars, Bar{c, won[0].Marks[k].FloatString(2), percent(won[0].Marks[k], five)})
		}
		return s, true
	}
	s.Place += ", shared"
	for _, w := range won {
		s.Names = append(s.Names, w.Name)
		s.Bars = append(s.Bars, Bar{w.Name + ", from " + w.Couple, w.Total.FloatString(2), percent(w.Total, five)})
	}
	return s, true
}

// Slides is the host's reveal, in the order it's announced: best meat, third,
// second and best cheese, then the winning couple. A place nobody holds, such
// as second when two cheeses share first, is left out.
func (r Results) Slides() []Slide {
	out := []Slide{{Style: "blue", Place: "Scoring is closed", Names: []string{"Ready for the results?"}, By: "Only your phone can see them. Mirror it to the TV, then start."}}
	add := func(s Slide, ok bool) {
		if ok {
			out = append(out, s)
		}
	}
	add(itemSlide("red", "Best meat", "Start with the meats", r.Meats, 1))
	add(itemSlide("blue", "Third place", "Third place cheese", r.Cheeses, 3))
	add(itemSlide("blue", "Second place", "Second place cheese", r.Cheeses, 2))
	add(itemSlide("yellow", "Best cheese", "And the best cheese is", r.Cheeses, 1))

	var won []CoupleResult
	for _, c := range r.Couples {
		if c.Place == 1 {
			won = append(won, c)
		}
	}
	if len(won) > 0 {
		s := Slide{Style: "blue", Place: "Winning couple", Next: "The winning couple", Score: won[0].Total.FloatString(2), OutOf: "out of 15"}
		if len(won) == 1 {
			s.Names, s.By = []string{won[0].Name}, "Highest total for everything they brought"
			for _, it := range won[0].Items {
				s.Bars = append(s.Bars, Bar{it.Name, it.Total.FloatString(2), percent(it.Total, five)})
			}
		} else {
			s.Place, s.By = "Winning couples, shared", "Level on their total and on taste"
			for _, c := range won {
				s.Names = append(s.Names, c.Name)
			}
		}
		out = append(out, s)
	}
	if len(out) == 1 {
		out = append(out, Slide{Style: "blue", Place: "No winners", Names: []string{"Nothing was scored"}, By: "There weren't any scorecards to count.", Next: "Continue"})
	}
	return out
}
