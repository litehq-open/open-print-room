package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func TestPairingCodeSingleUseAndTokenHashStored(t *testing.T) {
	env:=newTestEnv(t,nil)
	code,_,err:=env.svc.issuePairing("","desk");if err!=nil{t.Fatal(err)}
	body,_:=json.Marshal(pairRequest{Code:code,Version:"1.0.0",Queue:"Desk",PrinterName:"Desk"})
	request:=func() *httptest.ResponseRecorder {r:=httptest.NewRequest(http.MethodPost,"/print-pc/v1/pair",bytes.NewReader(body));r.RemoteAddr="192.0.2.1:1234";w:=httptest.NewRecorder();env.svc.handlePair(w,r);return w}
	first:=request();if first.Code!=http.StatusOK{t.Fatalf("first exchange status %d",first.Code)}
	var out pairResponse;if err:=json.Unmarshal(first.Body.Bytes(),&out);err!=nil{t.Fatal(err)}
	if out.Token==""||out.PrintPCID==""{t.Fatal("pair response omitted credentials")}
	stored,err:=os.ReadFile(filepath.Join(env.dir,"print_pcs.json"));if err!=nil{t.Fatal(err)}
	if strings.Contains(string(stored),out.Token)||!strings.Contains(string(stored),hashPairCode(out.Token)){t.Fatal("stored print PC token is not hash-only")}
	second:=request();if second.Code!=http.StatusNotFound{t.Fatalf("second exchange status %d",second.Code)}
}

func TestPairingFormatNormalizationAndRateReservation(t *testing.T) {
	code,err:=randomPairCode(); if err!=nil {t.Fatal(err)}
	if len(code)!=10 || strings.ContainsAny(code,"01ILO") { t.Fatalf("generated pairing code %q has wrong format",code) }
	if got,ok:=normalizePairCode(strings.ToLower(code[:5])+" - "+strings.ToLower(code[5:])); !ok||got!=code { t.Fatalf("normalized code = %q, %v; want %q",got,ok,code) }
	if _,ok:=normalizePairCode("00000-00000"); ok { t.Fatal("invalid pairing characters were accepted") }
	env:=newTestEnv(t,nil)
	var wg sync.WaitGroup; statuses:=make(chan int,20)
	for i:=0;i<20;i++ { wg.Add(1); go func(){ defer wg.Done(); r:=httptest.NewRequest(http.MethodPost,"/print-pc/v1/pair",strings.NewReader(`{"code":"bad"}`));r.RemoteAddr="192.0.2.45:1234";w:=httptest.NewRecorder();env.svc.handlePair(w,r);statuses<-w.Code }() }
	wg.Wait();close(statuses);notFound,limited:=0,0
	for status:=range statuses { if status==http.StatusNotFound {notFound++};if status==http.StatusTooManyRequests {limited++} }
	if notFound!=pairingRateLimit||limited!=10 {t.Fatalf("concurrent statuses: not-found=%d limited=%d",notFound,limited)}
	env.svc.mu.Lock()
	for i:=0;i<pairingFailureIPs+20;i++ { env.svc.reservePairAttemptLocked("198.51.100."+strconv.Itoa(i),env.svc.now()) }
	if len(env.svc.pairFailures)>pairingFailureIPs {t.Fatalf("pair failure map grew to %d",len(env.svc.pairFailures))}
	env.svc.reservePairAttemptLocked("203.0.113.8",env.svc.now().Add(2*time.Minute))
	if len(env.svc.pairFailures)!=1 {t.Fatalf("expired IP entries were not pruned: %d",len(env.svc.pairFailures))}
	env.svc.mu.Unlock()
	validEnv:=newTestEnv(t,nil);validCode,_,err:=validEnv.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
	for i:=0;i<pairingRateLimit-1;i++ { r:=httptest.NewRequest(http.MethodPost,"/print-pc/v1/pair",strings.NewReader(`{"code":"bad"}`));r.RemoteAddr="192.0.2.46:1234";w:=httptest.NewRecorder();validEnv.svc.handlePair(w,r);if w.Code!=http.StatusNotFound{t.Fatalf("invalid attempt %d status %d",i,w.Code)} }
	if w:=pairExchange(t,validEnv,validCode,"192.0.2.46:1235");w.Code!=http.StatusOK{t.Fatalf("valid tenth reserved attempt was blocked: %d",w.Code)}
}

func TestPairingSaveFailuresLeaveCodeRetryable(t *testing.T) {
	t.Run("new printer is removed when print computer write fails",func(t *testing.T){
		env:=newTestEnv(t,nil);code,_,err:=env.svc.issuePairing("","new desk");if err!=nil{t.Fatal(err)}
		env.svc.savePrintPCsHook=func()error{return errors.New("injected save failure")}
		w:=pairExchange(t,env,code,"192.0.2.69:1");if w.Code!=http.StatusInternalServerError{t.Fatalf("status %d",w.Code)}
		env.svc.mu.Lock();defer env.svc.mu.Unlock();if len(env.svc.printers)!=3||len(env.svc.printersByID)!=3{t.Fatalf("printer remained after failed pairing: %d / %d",len(env.svc.printers),len(env.svc.printersByID))}
	})
	t.Run("print computer write fails",func(t *testing.T){
		env:=newTestEnv(t,nil);code,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
		env.svc.savePrintPCsHook=func()error{return errors.New("injected save failure")}
		w:=pairExchange(t,env,code,"192.0.2.70:1");if w.Code!=http.StatusInternalServerError{t.Fatalf("status %d",w.Code)}
		rows,err:=readPairings(env.dir);if err!=nil||rows[0].Used{t.Fatalf("pairing after failed PC save = %+v, %v",rows,err)}
		env.svc.savePrintPCsHook=nil
		if retry:=pairExchange(t,env,code,"192.0.2.70:2");retry.Code!=http.StatusOK{t.Fatalf("retry status %d",retry.Code)}
	})
	t.Run("pairing write and rollback fail",func(t *testing.T){
		env:=newTestEnv(t,nil);code,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
		pcWrites:=0;env.svc.savePrintPCsHook=func()error{pcWrites++;if pcWrites==2{return errors.New("rollback failed")};return nil}
		env.svc.savePairingsHook=func()error{return errors.New("pairing save failed")}
		w:=pairExchange(t,env,code,"192.0.2.71:1");if w.Code!=http.StatusInternalServerError{t.Fatalf("status %d",w.Code)}
		rows,err:=readPairings(env.dir);if err!=nil||rows[0].Used{t.Fatalf("pairing after failure = %+v, %v",rows,err)}
		var pcs []PrintPCConfig;data,err:=os.ReadFile(filepath.Join(env.dir,"print_pcs.json"));if err!=nil||json.Unmarshal(data,&pcs)!=nil||len(pcs)!=1{t.Fatalf("expected inaccessible leftover PC: %v %s",err,data)}
		if pcs[0].TokenSHA256==""||pcs[0].TokenSHA256==hashPairCode(code){t.Fatal("leftover PC token is invalid")}
		env.svc.savePairingsHook=nil;env.svc.savePrintPCsHook=nil
		if retry:=pairExchange(t,env,code,"192.0.2.71:2");retry.Code!=http.StatusOK{t.Fatalf("retry status %d",retry.Code)}
	})
}

func TestPairingRestartPreservesUsedStateAndExpiry(t *testing.T) {
	env:=newTestEnv(t,nil);used,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
	unused,expiry,err:=env.svc.issuePairing("harbour-copy","copy");if err!=nil{t.Fatal(err)}
	if w:=pairExchange(t,env,used,"192.0.2.72:1");w.Code!=http.StatusOK{t.Fatalf("exchange status %d",w.Code)}
	restarted,err:=NewService(env.cfg,log.New(io.Discard,"",0));if err!=nil{t.Fatal(err)};defer restarted.Close()
	restarted.mu.Lock();defer restarted.mu.Unlock()
	usedFound,unusedFound:=false,false
	for _,row:=range restarted.pairings { if row.Hash==hashPairCode(used){usedFound=true;if !row.Used{t.Error("used pairing became usable after restart")}};if row.Hash==hashPairCode(unused){unusedFound=true;if row.Used||!row.Expires.Equal(expiry){t.Errorf("unused pairing changed after restart: %+v",row)}} }
	if !usedFound||!unusedFound{t.Fatalf("restart lost records: used=%v unused=%v",usedFound,unusedFound)}
}

func TestAdminPairAndWithdrawRequireSessionAndCSRF(t *testing.T) {
	env:=newTestEnv(t,nil)
	resp,_:=env.doForm(http.MethodPost,"/admin/print-pcs/pair","",url.Values{"csrf":{"x"},"label":{"<b>desk</b>"}})
	if resp.StatusCode!=http.StatusUnauthorized{t.Fatalf("unauthenticated create status %d",resp.StatusCode)}
	cookie,csrf:=env.adminLogin()
	resp,_=env.doForm(http.MethodPost,"/admin/print-pcs/pair",cookie,url.Values{"csrf":{"bad"},"label":{"<b>desk</b>"}})
	if resp.StatusCode!=http.StatusForbidden{t.Fatalf("bad CSRF create status %d",resp.StatusCode)}
	resp,body:=env.doForm(http.MethodPost,"/admin/print-pcs/pair",cookie,url.Values{"csrf":{csrf},"label":{"<b>desk</b>"}})
	if resp.StatusCode!=http.StatusCreated{t.Fatalf("pair create status %d: %s",resp.StatusCode,body)}
	code:=strings.TrimSpace(strings.TrimSuffix(strings.Split(strings.Split(string(body),"<strong>")[1],"</strong>")[0],"</strong>"))
	code=strings.ReplaceAll(code,"-","")
	w:=pairExchangeNamed(t,env,code,"192.0.2.80:1",`<svg onload=x>`);if w.Code!=http.StatusOK{t.Fatalf("pair exchange status %d",w.Code)}
	var paired pairResponse;if json.Unmarshal(w.Body.Bytes(),&paired)!=nil{t.Fatal("invalid pair response")}
	// The printer name and admin label are both rendered as text.
	env.svc.mu.Lock();env.svc.printPCs[len(env.svc.printPCs)-1].Label=`<img src=x>`;env.svc.mu.Unlock()
	resp,body=env.do(http.MethodGet,"/admin",cookie,nil,nil,"")
	if resp.StatusCode!=http.StatusOK||strings.Contains(string(body),"<img src=x>")||!strings.Contains(string(body),"&lt;img src=x&gt;")||strings.Contains(string(body),"<svg onload=x>")||!strings.Contains(string(body),"&lt;svg onload=x&gt;"){t.Fatalf("admin did not escape paired label and printer name: %s",body)}
	path:="/admin/print-pcs/"+paired.PrintPCID+"/withdraw"
	resp,_=env.doForm(http.MethodPost,path,"",url.Values{"csrf":{"x"}});if resp.StatusCode!=http.StatusUnauthorized{t.Fatalf("unauthenticated withdraw status %d",resp.StatusCode)}
	resp,_=env.doForm(http.MethodPost,path,cookie,url.Values{"csrf":{"bad"}});if resp.StatusCode!=http.StatusForbidden{t.Fatalf("bad CSRF withdraw status %d",resp.StatusCode)}
	resp,_=env.doForm(http.MethodPost,path,cookie,url.Values{"csrf":{csrf}});if resp.StatusCode!=http.StatusSeeOther{t.Fatalf("withdraw status %d",resp.StatusCode)}
	resp,_=env.do(http.MethodPost,"/print-pc/v1/claim","",map[string]string{"Authorization":"Bearer "+paired.Token},strings.NewReader(`{"print_pc":"`+paired.PrintPCID+`","wait_seconds":0}`),"application/json")
	if resp.StatusCode!=http.StatusUnauthorized{t.Fatalf("withdrawn token status %d",resp.StatusCode)}
}

func TestWithdrawRevokesConcurrentAuthenticatedRequests(t *testing.T) {
	env:=newTestEnv(t,nil);code,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
	w:=pairExchange(t,env,code,"192.0.2.90:1");var paired pairResponse;if w.Code!=http.StatusOK||json.Unmarshal(w.Body.Bytes(),&paired)!=nil{t.Fatalf("pairing failed: %d",w.Code)}
	cookie,csrf:=env.adminLogin();path:="/admin/print-pcs/"+paired.PrintPCID+"/withdraw"
	start:=make(chan struct{});var wg sync.WaitGroup;statuses:=make(chan int,2)
	wg.Add(2)
	go func(){defer wg.Done();<-start;resp,_:=env.doForm(http.MethodPost,path,cookie,url.Values{"csrf":{csrf}});statuses<-resp.StatusCode}()
	go func(){defer wg.Done();<-start;resp,_:=env.do(http.MethodPost,"/print-pc/v1/claim","",map[string]string{"Authorization":"Bearer "+paired.Token},strings.NewReader(`{"print_pc":"`+paired.PrintPCID+`","wait_seconds":0}`),"application/json");statuses<-resp.StatusCode}()
	close(start);wg.Wait();close(statuses);for status:=range statuses{if status!=http.StatusSeeOther&&status!=http.StatusNoContent&&status!=http.StatusUnauthorized{t.Errorf("concurrent request status %d",status)}}
	resp,_:=env.do(http.MethodPost,"/print-pc/v1/claim","",map[string]string{"Authorization":"Bearer "+paired.Token},strings.NewReader(`{"print_pc":"`+paired.PrintPCID+`","wait_seconds":0}`),"application/json")
	if resp.StatusCode!=http.StatusUnauthorized{t.Fatalf("request after withdrawal status %d",resp.StatusCode)}
}

func TestWithdrawStopsWaitingJobsFromBeingOfferedAgain(t *testing.T) {
	env:=newTestEnv(t,nil);code,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
	w:=pairExchange(t,env,code,"192.0.2.91:1");var paired pairResponse;if w.Code!=http.StatusOK||json.Unmarshal(w.Body.Bytes(),&paired)!=nil{t.Fatalf("pairing failed: %d",w.Code)}
	when:=time.Date(2027,1,2,12,0,0,0,time.UTC);env.svc.now=func()time.Time{return when}
	env.uploadOK(env.memberCookieAt("member-001",when,"harbour-front"),uploadOpts{printer:"harbour-front",copies:"1",color:"true",paper:"A4",pdf:makeTestPDF(2)})
	env.printAt(t,"member-002",when,1,2,"true","A4")
	jobs:=env.jobsFor("member-001");jobID:=jobs[len(jobs)-1].ID
	claimed:=env.claimOK(paired.Token,paired.PrintPCID);if claimed.JobID!=jobID{t.Fatalf("claimed %q, want %q",claimed.JobID,jobID)}
	cookie,csrf:=env.adminLogin();resp,_:=env.doForm(http.MethodPost,"/admin/print-pcs/"+paired.PrintPCID+"/withdraw",cookie,url.Values{"csrf":{csrf}})
	if resp.StatusCode!=http.StatusSeeOther{t.Fatalf("withdraw status %d",resp.StatusCode)}
	resp,body:=env.do(http.MethodGet,"/admin",cookie,nil,nil,"")
	if resp.StatusCode!=http.StatusOK||!strings.Contains(string(body),"Detail: printer removed"){t.Fatalf("queue did not show printer removed: %s",body)}
	resp,_,_ = env.claim(testPCFrontToken,"harbour-front",0);if resp.StatusCode!=http.StatusNoContent{t.Fatalf("another PC received withdrawn job: %d",resp.StatusCode)}
	if jobs:=env.jobsFor("member-001");len(jobs)!=1||jobs[0].State!=protocol.StateFailed||jobs[0].Detail!="printer removed"{t.Fatalf("withdrawn job state = %+v",jobs)}
	printed:=env.jobsFor("member-002");if len(printed)!=1||printed[0].State!=protocol.StatePrinted||printed[0].PagesPrinted!=2{t.Fatalf("printed job changed during withdrawal: %+v",printed)}
}

func pairExchange(t *testing.T,env *testEnv,code,remote string)*httptest.ResponseRecorder { return pairExchangeNamed(t,env,code,remote,"Desk") }
func pairExchangeNamed(t *testing.T,env *testEnv,code,remote,name string)*httptest.ResponseRecorder { t.Helper();body,_:=json.Marshal(pairRequest{Code:code,Version:"1.0.0",Queue:"Desk",PrinterName:name});r:=httptest.NewRequest(http.MethodPost,"/print-pc/v1/pair",bytes.NewReader(body));r.RemoteAddr=remote;w:=httptest.NewRecorder();env.svc.handlePair(w,r);return w }
func readPairings(dir string)([]pairingRecord,error){data,err:=os.ReadFile(filepath.Join(dir,"pairing.json"));if err!=nil{return nil,err};var rows []pairingRecord;err=json.Unmarshal(data,&rows);return rows,err}

func TestPairingExpiryAndVersionComparison(t *testing.T) {
	env:=newTestEnv(t,nil);now:=time.Date(2027,1,2,0,0,0,0,time.UTC);env.svc.now=func()time.Time{return now}
	code,expires,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)};if !expires.Equal(now.Add(pairingLifetime)){t.Fatal("unexpected expiry")}
	now=expires
	body,_:=json.Marshal(pairRequest{Code:code,Version:"1.0.0"});r:=httptest.NewRequest(http.MethodPost,"/print-pc/v1/pair",bytes.NewReader(body));r.RemoteAddr="192.0.2.2:1234";w:=httptest.NewRecorder();env.svc.handlePair(w,r)
	if w.Code!=http.StatusNotFound{t.Fatalf("expired exchange status %d",w.Code)}
	if !numericVersionLess("1.0.9","1.1.0")||numericVersionLess("1.10.0","1.9.99"){t.Fatal("numeric version comparison is incorrect")}
}
