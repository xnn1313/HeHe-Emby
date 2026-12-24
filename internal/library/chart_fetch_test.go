package library

import "testing"

func TestParseTMDBList(t *testing.T) {
	got, err := ParseTMDBList([]byte(`{"results":[{"id":10,"title":"A","release_date":"2020-01-01"},{"id":11,"name":"B","first_air_date":"2021-05-01"}]}`))
	if err != nil || len(got) != 2 || got[0].ProviderIDs["tmdb"] != "10" || got[1].Title != "B" || got[1].Year != 2021 || got[1].Rank != 2 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

func TestParseAniListAndGreyed(t *testing.T) {
	got, err := ParseAniList([]byte(`{"data":{"Page":{"media":[{"id":1,"seasonYear":2024,"title":{"romaji":"R","english":"E"}}]}}}`))
	if err != nil || len(got) != 1 || got[0].Title != "E" || got[0].ProviderIDs["anilist"] != "1" {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	if _, err := FetcherFor(ChartDouban, nil); err == nil {
		t.Fatal("douban must stay greyed")
	}
}
