package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func TestAddSheets(t *testing.T) {
	cases := []struct { pages, copies int; duplex bool; two, one int }{
		{1,1,true,0,1}, {2,1,true,1,0}, {3,1,true,1,1}, {5,3,true,6,3},
		{1000000,2,true,1000000,0}, {3,4,false,0,12},
	}
	for _, tc := range cases { two, one := addSheets(tc.pages,tc.copies,tc.duplex); if two!=tc.two || one!=tc.one { t.Errorf("addSheets(%d,%d,%t) = %d,%d; want %d,%d",tc.pages,tc.copies,tc.duplex,two,one,tc.two,tc.one) } }
}

func TestPageCountsWeekCutsAndRangeClip(t *testing.T) {
	env:=newTestEnv(t,nil)
	jan2:=time.Date(2027,1,2,12,0,0,0,time.UTC); jan8:=time.Date(2027,1,8,12,0,0,0,time.UTC)
	env.svc.mu.Lock()
	for id,when:=range map[string]time.Time{"job-a":jan2,"job-b":jan8} { printed:=when; env.svc.jobs[id]=&JobRecord{ID:id,Person:"member-001",Printer:"harbour-front",Options:protocol.Options{Paper:"A4",Copies:1,Duplex:true},Pages:3,State:protocol.StatePrinted,PrintedAt:&printed} }
	env.svc.mu.Unlock()
	counts,message:=env.svc.pageCountsForPeriod("2027-01-02","2027-01-08",time.UTC)
	if message!="" || len(counts)!=1 { t.Fatalf("counts=%+v message=%q",counts,message) }
	if len(counts[0].Weeks)!=2 { t.Fatalf("weeks=%+v, want two range-clipped weeks",counts[0].Weeks) }
	if counts[0].Weeks[0].WeekStart!="2027-01-02" || counts[0].Weeks[0].WeekEnd!="2027-01-03" || counts[0].Weeks[1].WeekStart!="2027-01-04" || counts[0].Weeks[1].WeekEnd!="2027-01-08" { t.Errorf("week boundaries = %+v",counts[0].Weeks) }
	if counts[0].TwoSidedSheets!=2 || counts[0].OneSidedSheets!=2 { t.Errorf("sheet totals = %d two-sided, %d one-sided",counts[0].TwoSidedSheets,counts[0].OneSidedSheets) }
}

func TestAdminCompanySetting(t *testing.T) {
	env:=newTestEnv(t,nil); cookie,csrf:=env.adminLogin()
	resp,_:=env.doForm(http.MethodPost,"/admin/people/member-001/company",cookie,url.Values{"csrf":{"wrong"},"company":{"Harbour House"}})
	if resp.StatusCode!=http.StatusForbidden { t.Fatalf("bad CSRF status = %d, want 403",resp.StatusCode) }
	resp,_=env.doForm(http.MethodPost,"/admin/people/member-001/company",cookie,url.Values{"csrf":{csrf},"company":{"Harbour House"}})
	if resp.StatusCode!=http.StatusSeeOther { t.Fatalf("set company status = %d, want 303",resp.StatusCode) }
	pageResp,body:=env.do(http.MethodGet,"/admin",cookie,nil,nil,"")
	if pageResp.StatusCode!=http.StatusOK || !strings.Contains(string(body),"Harbour House") { t.Fatalf("admin page does not show company (status %d)",pageResp.StatusCode) }
	auth:=map[string]string{"Authorization":"Bearer "+testConnectedToken}
	peopleResp,peopleBody:=env.do(http.MethodGet,"/connected/v1/people","",auth,nil,"")
	if peopleResp.StatusCode!=http.StatusOK || !strings.Contains(string(peopleBody),`"company":"Harbour House"`) { t.Fatalf("connected people does not include company: %s",peopleBody) }
	member:=env.memberCookie("member-001","harbour-front")
	env.uploadOK(member,uploadOpts{printer:"harbour-front",pdf:makeTestPDF(1)})
	resp,_=env.doForm(http.MethodPost,"/admin/people/member-001/company",cookie,url.Values{"csrf":{csrf},"company":{""}})
	if resp.StatusCode!=http.StatusSeeOther { t.Fatalf("clear company status = %d, want 303",resp.StatusCode) }
	if got:=env.svc.companies["member-001"]; got!="" { t.Errorf("company after clear = %q",got) }
	jobs:=env.jobsFor("member-001")
	if len(jobs)!=1 || jobs[0].Company!="Harbour House" { t.Errorf("job company snapshot = %+v",jobs) }
}

func TestConfigPeopleStringAndObject(t *testing.T) {
	var cfg Config
	err:=json.Unmarshal([]byte(`{"people":["member-001",{"person":"member-002","company":"Harbour House"}]}`),&cfg)
	if err!=nil { t.Fatal(err) }
	if len(cfg.People)!=2 || cfg.People[0]!="member-001" || cfg.People[1]!="member-002" || cfg.Companies["member-002"]!="Harbour House" { t.Fatalf("decoded people = %#v, companies = %#v",cfg.People,cfg.Companies) }
}
