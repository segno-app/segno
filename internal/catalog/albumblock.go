package catalog

// AlbumBlockMinSongs is the fewest consecutive songs that form an album block (BP-Q-07, contract §7.9.15).
const AlbumBlockMinSongs = 3

// AlbumBlocks returns the album blocks of a queue's songs (in item order; nil = a missing song) as [start, end) item
// ranges (BP-Q-07, contract §7.9.15): at least AlbumBlockMinSongs consecutive items of one album, in any track order.
// A missing song and a song without an album never belong to a block. Every other item is a plain row.
func AlbumBlocks(songs []*Song) [][2]int {
	var out [][2]int
	for i := 0; i < len(songs); {
		j := i + 1
		if s := songs[i]; s != nil && s.AlbumID != "" {
			for j < len(songs) && songs[j] != nil && songs[j].AlbumID == s.AlbumID {
				j++
			}
			if j-i >= AlbumBlockMinSongs {
				out = append(out, [2]int{i, j})
			}
		}
		i = j
	}
	return out
}
