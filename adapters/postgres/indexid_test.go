package postgres

import "testing"

func TestIndexIDTakesTableSchema(t *testing.T) {
	for ddl, want := range map[string]string{
		`CREATE INDEX comments_by_author ON report.comments USING btree (author_id)`: "index:report.comments_by_author",
		`CREATE UNIQUE INDEX "ix" ON ONLY "report"."comments" (a)`:                   "index:report.ix",
		`CREATE INDEX account_email ON public.account USING btree (email)`:           "index:public.account_email",
		`CREATE INDEX account_email ON account (email)`:                              "index:public.account_email",
	} {
		m := createIndexRe.FindStringSubmatch(ddl)
		if m == nil || indexID(m[4], m[6]) != want {
			t.Errorf("%s: got %v, want %s", ddl, m, want)
		}
	}
}
