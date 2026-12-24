package catalog

// Credits: the server tells clients which parts of an artist credit are links, so no client parses
// names. A credit is a list of pieces in display order; a piece with an artistId is a link.

// CreditPart is one piece of a credit.
type CreditPart struct {
	Text     string `json:"text"`
	ArtistID string `json:"artistId,omitempty"`
}

// albumCredit is the album artists joined with " & ", each a link.
func albumCredit(artists []Ref) []CreditPart {
	out := []CreditPart{}
	for i, a := range artists {
		if i > 0 {
			out = append(out, CreditPart{Text: " & "})
		}
		out = append(out, CreditPart{Text: a.Name, ArtistID: a.ID})
	}
	return out
}

// songCredit is the song's artists, each a link: its album's artists, or the track artists on compilations, as the
// scanner links them (the names look the same everywhere, no linking inside tagged credit text). A song
// without any shows its credit text unlinked.
func songCredit(text string, artists []Ref) []CreditPart {
	if len(artists) == 0 {
		return []CreditPart{{Text: text}}
	}
	return albumCredit(artists)
}
