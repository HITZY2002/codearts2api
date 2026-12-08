package upstream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func creditStatDoc(metrics ...map[string]any) map[string]any {
	items := make([]any, 0, len(metrics))
	for _, m := range metrics {
		items = append(items, m)
	}
	return map[string]any{"metrics": items}
}

func TestParseCreditStatMissingTotalMetricIsUnknown(t *testing.T) {
	doc := creditStatDoc(map[string]any{
		"name":                           "usageBasicPackageCredit",
		"package_credit_amount":          100.0,
		"package_credit_used":            10.0,
		"package_credit_remain":          90.0,
		"package_credit_expiring_amount": 5.0,
	})
	st, err := ParseCreditStat(doc)
	if err == nil || st != nil {
		t.Fatalf("missing usageTotalPackageCredit must be unknown, got st=%+v err=%v", st, err)
	}
}

func TestParseCreditStatMalformedTotalIsRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
	}{
		{name: "missing amount", value: nil},
		{name: "non numeric", value: "not-a-number"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := map[string]any{"name": "usageTotalPackageCredit"}
			if tc.value != nil {
				m["package_credit_amount"] = tc.value
			}
			st, err := ParseCreditStat(creditStatDoc(m))
			if err == nil || st != nil {
				t.Fatalf("malformed total must be rejected, got st=%+v err=%v", st, err)
			}
		})
	}
}

func TestParseCreditStatAcceptsRealZeroTotal(t *testing.T) {
	doc := creditStatDoc(map[string]any{
		"name":                           "usageTotalPackageCredit",
		"package_credit_amount":          0.0,
		"package_credit_used":            0.0,
		"package_credit_remain":          0.0,
		"package_credit_expiring_amount": 0.0,
	})
	st, err := ParseCreditStat(doc)
	if err != nil || st == nil {
		t.Fatalf("real zero total is valid, got st=%+v err=%v", st, err)
	}
	if st.Total != 0 || st.Used != 0 || st.Remain != 0 {
		t.Fatalf("zero snapshot parsed as %+v, want all zero", st)
	}
}

func TestParseCreditStatReadsValidatedTotals(t *testing.T) {
	doc := creditStatDoc(
		map[string]any{
			"name":                           "usageTotalPackageCredit",
			"package_credit_amount":          500.0,
			"package_credit_used":            120.0,
			"package_credit_remain":          380.0,
			"package_credit_expiring_amount": 20.0,
		},
		map[string]any{
			"name": "usageBasicPackageCredit", "package_credit_amount": 300.0,
			"package_credit_used": 100.0, "package_credit_remain": 200.0,
		},
	)
	st, err := ParseCreditStat(doc)
	if err != nil || st == nil {
		t.Fatalf("valid snapshot rejected: st=%+v err=%v", st, err)
	}
	if st.Total != 500 || st.Used != 120 || st.Remain != 380 || st.Expiring != 20 {
		t.Fatalf("totals = %+v, want total=500 used=120 remain=380 expiring=20", st)
	}
	if st.Basic.Total != 300 || st.Basic.Remain != 200 {
		t.Fatalf("basic bucket = %+v", st.Basic)
	}
}

func TestCreditStatisticsEndpointMissingTotalIsUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != EpCreditStatistics {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"metrics":[{"name":"usageBasicPackageCredit","package_credit_amount":100,"package_credit_used":0,"package_credit_remain":100}]}`)
	}))
	defer srv.Close()
	c := New(time.Second)
	c.snapBase = srv.URL
	st, _, err := c.CreditStatistics(context.Background(), SignCredential{AccessKeyID: "ak", SecretAccessKey: "sk", SecurityToken: "token"})
	if err == nil || st != nil {
		t.Fatalf("endpoint missing total must stay unknown, got st=%+v err=%v", st, err)
	}
}

func TestCreditStatisticsEndpointRealZeroIsValid(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"end_date":"2026-12-31","metrics":[{"name":"usageTotalPackageCredit","package_credit_amount":0,"package_credit_used":0,"package_credit_remain":0}]}`)
	}))
	defer srv.Close()
	c := New(time.Second)
	c.snapBase = srv.URL
	st, _, err := c.CreditStatistics(context.Background(), SignCredential{AccessKeyID: "ak", SecretAccessKey: "sk", SecurityToken: "token"})
	if err != nil || st == nil {
		t.Fatalf("real zero snapshot rejected: st=%+v err=%v", st, err)
	}
	if st.Total != 0 || st.Used != 0 || st.Remain != 0 || st.FetchedAt == 0 {
		t.Fatalf("snapshot = %+v, want measured zero with fetch time", st)
	}
}

func TestConfirmedCampaignTitleDoesNotReportCredits(t *testing.T) {
	for _, status := range []string{"CONFIRMED", "CONSUMED"} {
		c := &Client{}
		campaign := CreditCampaign{
			ID: 4, Title: "新用户注册送 4000 积分", Status: status,
			BenefitUnit: "CREDIT", BenefitAmount: 4000, PendingTotalAmount: 4000,
		}
		res := c.claimCreditCampaign(context.Background(), SignCredential{}, campaign, time.Now())
		if !res.OK || res.Status != status {
			t.Fatalf("%s result = %+v", status, res)
		}
		if res.Credits != 0 {
			t.Fatalf("%s campaign inferred %g credits from title/amount, want 0", status, res.Credits)
		}
	}
}

func TestParseCreditStatRequiresPackageRemain(t *testing.T) {
	doc := creditStatDoc(map[string]any{
		"name":                  "usageTotalPackageCredit",
		"package_credit_amount": 100.0,
		"package_credit_used":   20.0,
	})
	st, err := ParseCreditStat(doc)
	if err == nil || st != nil {
		t.Fatalf("expected error when package_credit_remain is missing, got st=%+v err=%v", st, err)
	}
}
