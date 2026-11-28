package web

import (
	"net/http"

	"gitpit/internal/auth"
	"gitpit/internal/repo"
)

const railLimit = 500

// railData feeds the "reporail" template: every repo the viewer can read, grouped by owner.
type railData struct {
	Groups  []railGroup
	More    bool
	MoreURL string
}

type railGroup struct {
	Owner      string
	Mine, Open bool
	Rows       []railRow
}

type railRow struct {
	Owner, Name  string
	Private, Cur bool
}

// loadRail runs the one rail query for this request (cur = repo being viewed, may be nil).
func (s *Server) loadRail(r *http.Request, cur *repo.Repo) (*railData, error) {
	viewer := auth.UserFrom(r.Context())
	rs, err := s.Repos.ListVisible(r.Context(), viewer, railLimit)
	if err != nil {
		return nil, err
	}
	d := &railData{More: len(rs) > railLimit, MoreURL: "/search?type=repos"}
	if d.More {
		rs = rs[:railLimit]
	}
	if viewer != nil {
		d.MoreURL = "/" + viewer.Username
	}
	idx := map[string]int{} // owner -> index in Groups; the viewer's own group goes first
	for _, rp := range rs {
		i, ok := idx[rp.Owner]
		if !ok {
			g := railGroup{Owner: rp.Owner, Mine: viewer != nil && rp.OwnerID == viewer.ID}
			if g.Mine {
				d.Groups = append([]railGroup{g}, d.Groups...)
				for k := range idx {
					idx[k]++
				}
				i = 0
			} else {
				d.Groups = append(d.Groups, g)
				i = len(d.Groups) - 1
			}
			idx[rp.Owner] = i
		}
		isCur := cur != nil && cur.ID == rp.ID
		d.Groups[i].Rows = append(d.Groups[i].Rows, railRow{Owner: rp.Owner, Name: rp.Name, Private: !rp.Public(), Cur: isCur})
		d.Groups[i].Open = d.Groups[i].Open || isCur
	}
	return d, nil
}
