package web

// Template data. Every string reaches the page only through html/template's escaping.

type base struct {
	Title string
	// CSRF is empty on pages shown without a session.
	CSRF string
}

type loginPage struct {
	base
	Path string
}

type compRow struct {
	Name, URL, State, Access, Usage, Running string
	Objects                                  int64
	OverQuota                                bool
}

type overview struct {
	base
	Rows []compRow
}

type crumb struct{ Label, URL string }

type entry struct {
	// Name is relative to the browsed folder; Value is the full key or prefix.
	Name, Value, URL, Size, Modified string
}

type dest struct {
	Name     string
	Selected bool
}

type browsePage struct {
	base
	Name, Prefix, Action, Up string
	Comp                     compRow
	Active, ReadWrite        bool
	Crumbs                   []crumb
	Folders, Files           []entry
	Next                     string
	Dests                    []dest
}

type errView struct{ Heading, Code, Message string }

type result struct {
	base
	Error           *errView
	Done, Problems  []string
	Back, BackLabel string
}
