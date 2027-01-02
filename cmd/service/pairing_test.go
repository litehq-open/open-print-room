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

	"github.com/litehq-open/open-print-room/internal/ipp"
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

func TestUniqueGeneratedIDsSkipCollisions(t *testing.T) {
	candidates:=[]string{"deadbeef00000000","0102030400000000"};next:=func()(string,error){v:=candidates[0];candidates=candidates[1:];return v,nil}
	used:=map[string]bool{"pc-deadbeef":true};id,err:=uniqueGeneratedID("pc-",func(id string)bool{return used[id]},next);if err!=nil||id!="pc-01020304"{t.Fatalf("print PC id = %q, %v",id,err)}
	candidates=[]string{"cafebabe00000000","1111111100000000"};used=map[string]bool{"printer-cafebabe":true};id,err=uniqueGeneratedID("printer-",func(id string)bool{return used[id]},next);if err!=nil||id!="printer-11111111"{t.Fatalf("printer id = %q, %v",id,err)}
}

func TestUniqueGeneratedIDsSkipConfigAndPairedIDs(t *testing.T) {
	env:=newTestEnv(t,func(cfg *Config){
		cfg.PrintPCs=append(cfg.PrintPCs,PrintPCConfig{ID:"pc-aaaaaaaa",Printer:"harbour-front",TokenSHA256:protocol.HashToken("extra-config-pc-token")})
		cfg.Printers=append(cfg.Printers,protocol.Printer{ID:"printer-aaaaaaaa",Name:"Config printer",Paper:[]string{"A4"}})
	})
	env.svc.mu.Lock()
	defer env.svc.mu.Unlock()
	env.svc.printPCs=append(env.svc.printPCs,PrintPCConfig{ID:"pc-bbbbbbbb",Printer:"harbour-front",Paired:true})
	env.svc.pairedPrinterIDs["printer-bbbbbbbb"]=true
	env.svc.printersByID["printer-bbbbbbbb"]=protocol.Printer{ID:"printer-bbbbbbbb",Name:"Paired printer",Paper:[]string{"A4"}}
	seq:=[]string{"aaaaaaaa0000","bbbbbbbb0000","cccccccc0000"}
	env.svc.newIDSecret=func()(string,error){v:=seq[0];seq=seq[1:];return v,nil}
	id,err:=env.svc.uniquePrintPCIDLocked();if err!=nil||id!="pc-cccccccc"{t.Fatalf("print PC id = %q, %v; want pc-cccccccc",id,err)}
	seq=[]string{"aaaaaaaa0000","bbbbbbbb0000","dddddddd0000"}
	id,err=env.svc.uniquePrinterIDLocked();if err!=nil||id!="printer-dddddddd"{t.Fatalf("printer id = %q, %v; want printer-dddddddd",id,err)}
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
	t.Run("atomic commit write fails",func(t *testing.T){
		env:=newTestEnv(t,nil)
		firstCode,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
		if w:=pairExchange(t,env,firstCode,"192.0.2.70:0");w.Code!=http.StatusOK{t.Fatalf("first pair status %d",w.Code)}
		code,_,err:=env.svc.issuePairing("","new desk");if err!=nil{t.Fatal(err)}
		env.svc.savePrintPCsHook=func()error{return errors.New("injected commit failure")}
		w:=pairExchange(t,env,code,"192.0.2.71:1");if w.Code!=http.StatusInternalServerError{t.Fatalf("status %d",w.Code)}
		var store printPCStore;data,err:=os.ReadFile(filepath.Join(env.dir,"print_pcs.json"))
		if err!=nil||json.Unmarshal(data,&store)!=nil||len(store.PrintPCs)!=3{t.Fatalf("PC store after failed commit: %v %s",err,data)}
		if len(store.PairedPrinters)!=0{t.Fatalf("paired printers on disk after failed commit = %d, want 0",len(store.PairedPrinters))}
		for _,used:=range store.UsedCodes{if used.Hash==hashPairCode(code){t.Fatal("failed code was marked used on disk")}}
		env.svc.mu.Lock()
		if len(env.svc.printPCs)!=3{t.Fatalf("in-memory PC count %d, want 3",len(env.svc.printPCs))}
		if len(env.svc.printers)!=3||len(env.svc.printersByID)!=3{t.Fatalf("printer remained in memory after failed commit: %d / %d",len(env.svc.printers),len(env.svc.printersByID))}
		if len(env.svc.pairedPrinters)!=0{t.Fatalf("paired printer records in memory = %d, want 0",len(env.svc.pairedPrinters))}
		env.svc.mu.Unlock()
		restarted,err:=NewService(env.cfg,log.New(io.Discard,"",0));if err!=nil{t.Fatal(err)}
		restarted.mu.Lock()
		if len(restarted.printPCs)!=3||len(restarted.printers)!=3||len(restarted.pairedPrinters)!=0{t.Fatalf("restart after failed commit: pcs=%d printers=%d paired=%d",len(restarted.printPCs),len(restarted.printers),len(restarted.pairedPrinters))}
		for _,row:=range restarted.pairings{if row.Hash==hashPairCode(code)&&row.Used{t.Fatal("failed code marked used after restart")}}
		restarted.mu.Unlock();restarted.Close()
		env.svc.savePrintPCsHook=nil
		if retry:=pairExchange(t,env,code,"192.0.2.71:2");retry.Code!=http.StatusOK{t.Fatalf("retry status %d",retry.Code)}
		restarted,err=NewService(env.cfg,log.New(io.Discard,"",0));if err!=nil{t.Fatal(err)}
		restarted.mu.Lock()
		if len(restarted.printPCs)!=4||len(restarted.pairedPrinters)!=1{t.Fatalf("restart after retry: pcs=%d paired=%d",len(restarted.printPCs),len(restarted.pairedPrinters))}
		for _,row:=range restarted.pairings{if row.Hash==hashPairCode(code)&&!row.Used{t.Fatal("committed code usable after restart")}}
		restarted.mu.Unlock();restarted.Close()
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

func TestConsumedCodeHashTakesPrecedenceOverPairingFile(t *testing.T) {
	env:=newTestEnv(t,nil);code,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
	if w:=pairExchange(t,env,code,"192.0.2.73:1");w.Code!=http.StatusOK{t.Fatalf("pair status %d",w.Code)}
	rows,err:=readPairings(env.dir);if err!=nil{t.Fatal(err)}
	for i:=range rows{if rows[i].Hash==hashPairCode(code){rows[i].Used=false}}
	data,err:=json.MarshalIndent(rows,"","  ");if err!=nil{t.Fatal(err)}
	if err:=os.WriteFile(filepath.Join(env.dir,"pairing.json"),data,0o600);err!=nil{t.Fatal(err)}
	restarted,err:=NewService(env.cfg,log.New(io.Discard,"",0));if err!=nil{t.Fatal(err)};defer restarted.Close()
	body,_:=json.Marshal(pairRequest{Code:code,Version:"1.0.0",Queue:"Desk",PrinterName:"Desk"})
	r:=httptest.NewRequest(http.MethodPost,"/print-pc/v1/pair",bytes.NewReader(body));r.RemoteAddr="192.0.2.73:2";w:=httptest.NewRecorder();restarted.handlePair(w,r)
	if w.Code!=http.StatusNotFound{t.Fatalf("reused code after restart status %d, want 404",w.Code)}
	restarted.mu.Lock();used:=false;for _,row:=range restarted.pairings{if row.Hash==hashPairCode(code){used=row.Used}};restarted.mu.Unlock()
	if !used{t.Fatal("consumed hash was not marked used on load")}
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
	env.printAt(t,"member-002",when,1,2,"true","A4")
	env.uploadOK(env.memberCookieAt("member-001",when,"harbour-front"),uploadOpts{printer:"harbour-front",copies:"1",color:"true",paper:"A4",pdf:makeTestPDF(2)})
	claimed:=env.claimOK(paired.Token,paired.PrintPCID);if claimed.JobID==""{t.Fatal("paired print computer received no job")}
	cookie,csrf:=env.adminLogin();resp,_:=env.doForm(http.MethodPost,"/admin/print-pcs/"+paired.PrintPCID+"/withdraw",cookie,url.Values{"csrf":{csrf}})
	if resp.StatusCode!=http.StatusSeeOther{t.Fatalf("withdraw status %d",resp.StatusCode)}
	resp,body:=env.do(http.MethodGet,"/admin",cookie,nil,nil,"")
	if resp.StatusCode!=http.StatusOK||!strings.Contains(string(body),"Detail: printer removed"){t.Fatalf("queue did not show printer removed: %s",body)}
	resp,_,_ = env.claim(testPCFrontToken,"harbour-front-pc",0);if resp.StatusCode!=http.StatusNoContent{t.Fatalf("another PC received withdrawn job: %d",resp.StatusCode)}
	if jobs:=env.jobsFor("member-001");len(jobs)!=1||jobs[0].State!=protocol.StateFailed||jobs[0].Detail!="printer removed"{t.Fatalf("withdrawn job state = %+v",jobs)}
	printed:=env.jobsFor("member-002");if len(printed)!=1||printed[0].State!=protocol.StatePrinted||printed[0].PagesPrinted!=2{t.Fatalf("printed job changed during withdrawal: %+v",printed)}
}

func TestWithdrawLastPairedComputerRemovesPairedPrinter(t *testing.T) {
	for _,order:=range [][]int{{0,1},{1,0}} {
		env:=newTestEnv(t,nil)
		code,_,err:=env.svc.issuePairing("","paired desk");if err!=nil{t.Fatal(err)}
		w:=pairExchange(t,env,code,"192.0.2.92:1");var first pairResponse
		if w.Code!=http.StatusOK||json.Unmarshal(w.Body.Bytes(),&first)!=nil{t.Fatalf("first pair status %d",w.Code)}
		code,_,err=env.svc.issuePairing(first.PrinterID,"paired desk");if err!=nil{t.Fatal(err)}
		w=pairExchange(t,env,code,"192.0.2.92:2");var second pairResponse
		if w.Code!=http.StatusOK||json.Unmarshal(w.Body.Bytes(),&second)!=nil{t.Fatalf("second pair status %d",w.Code)}
		if second.PrinterID!=first.PrinterID{t.Fatalf("second printer id = %q, want %q",second.PrinterID,first.PrinterID)}
		addressToken:=env.ippNewAddress("member-001",first.PrinterID)
		cookie,csrf:=env.adminLogin();pcs:=[]pairResponse{first,second}
		for _,which:=range order {
			resp,_:=env.doForm(http.MethodPost,"/admin/print-pcs/"+pcs[which].PrintPCID+"/withdraw",cookie,url.Values{"csrf":{csrf}})
			if resp.StatusCode!=http.StatusSeeOther{t.Fatalf("withdraw status %d",resp.StatusCode)}
			env.svc.mu.Lock();_,exists:=env.svc.printersByID[first.PrinterID];pairedCount:=len(env.svc.pairedPrinters);env.svc.mu.Unlock()
			if which==order[0] {
				if !exists||pairedCount!=1{t.Fatal("paired printer removed while another paired computer remained")}
				restarted,err:=NewService(env.cfg,log.New(io.Discard,"",0));if err!=nil{t.Fatal(err)}
				restarted.mu.Lock();_,restartExists:=restarted.printersByID[first.PrinterID];restartPaired:=restarted.pairedPrinterIDs[first.PrinterID];restarted.mu.Unlock();restarted.Close()
				if !restartExists||!restartPaired{t.Fatal("paired printer ownership was not durable after creator withdrawal")}
			} else {
				if exists||pairedCount!=0{t.Fatal("paired printer remained after last computer was withdrawn")}
				_,_,ippResp:=ippDo(t,env,addressToken,ippGetPrinterRequest(1))
				if ippResp.Status!=ipp.StatusClientErrorNotAuthorized{t.Fatalf("address after printer removal status = 0x%04X, want 0x0403",uint16(ippResp.Status))}
				restarted,err:=NewService(env.cfg,log.New(io.Discard,"",0));if err!=nil{t.Fatal(err)}
				restarted.mu.Lock();_,restartExists:=restarted.printersByID[first.PrinterID];restartPairedCount:=len(restarted.pairedPrinters);restarted.mu.Unlock();restarted.Close()
				if restartExists||restartPairedCount!=0{t.Fatal("removed paired printer returned after restart")}
			}
		}
	}
	t.Run("config-file printer is never removed",func(t *testing.T){
		env:=newTestEnv(t,nil);code,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
		w:=pairExchange(t,env,code,"192.0.2.92:3");var paired pairResponse
		if w.Code!=http.StatusOK||json.Unmarshal(w.Body.Bytes(),&paired)!=nil{t.Fatalf("pair status %d",w.Code)}
		cookie,csrf:=env.adminLogin()
		resp,_:=env.doForm(http.MethodPost,"/admin/print-pcs/"+paired.PrintPCID+"/withdraw",cookie,url.Values{"csrf":{csrf}})
		if resp.StatusCode!=http.StatusSeeOther{t.Fatalf("withdraw status %d",resp.StatusCode)}
		env.svc.mu.Lock();_,exists:=env.svc.printersByID["harbour-front"];env.svc.mu.Unlock()
		if !exists{t.Fatal("config-file printer was removed")}
		resp,_=env.doForm(http.MethodPost,"/admin/print-pcs/harbour-front-pc/withdraw",cookie,url.Values{"csrf":{csrf}})
		if resp.StatusCode!=http.StatusNotFound{t.Fatalf("config-file PC withdrawal status %d",resp.StatusCode)}
		env.svc.mu.Lock();_,exists=env.svc.printersByID["harbour-front"];env.svc.mu.Unlock()
		if !exists{t.Fatal("config-file printer was removed after config PC withdrawal attempt")}
	})
}

func pcHeartbeat(t *testing.T,env *testEnv,token,pcID string) int {
	t.Helper()
	body,_:=json.Marshal(protocol.HeartbeatRequest{PrintPC:pcID,Version:"1.0.0"})
	resp,_:=env.do(http.MethodPost,"/print-pc/v1/heartbeat","",map[string]string{"Authorization":"Bearer "+token},bytes.NewReader(body),"application/json")
	return resp.StatusCode
}

func TestWithdrawSaveFailures(t *testing.T) {
	t.Run("revocation save failure keeps token and waiting job",func(t *testing.T){
		env:=newTestEnv(t,nil);code,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
		w:=pairExchange(t,env,code,"192.0.2.93:1");var paired pairResponse
		if w.Code!=http.StatusOK||json.Unmarshal(w.Body.Bytes(),&paired)!=nil{t.Fatalf("pair status %d",w.Code)}
		when:=time.Date(2027,1,2,12,0,0,0,time.UTC);env.svc.now=func()time.Time{return when}
		env.uploadOK(env.memberCookieAt("member-001",when,"harbour-front"),uploadOpts{printer:"harbour-front",copies:"1",color:"true",paper:"A4",pdf:makeTestPDF(1)})
		env.svc.savePrintPCsHook=func()error{return errors.New("injected revocation write failure")}
		cookie,csrf:=env.adminLogin()
		resp,_:=env.doForm(http.MethodPost,"/admin/print-pcs/"+paired.PrintPCID+"/withdraw",cookie,url.Values{"csrf":{csrf}})
		if resp.StatusCode!=http.StatusInternalServerError{t.Fatalf("withdraw status %d, want 500",resp.StatusCode)}
		if status:=pcHeartbeat(t,env,paired.Token,paired.PrintPCID);status!=http.StatusOK{t.Fatalf("token after failed withdrawal status %d, want 200",status)}
		if jobs:=env.jobsFor("member-001");len(jobs)!=1||jobs[0].State!=protocol.StateQueued{t.Fatalf("job after failed withdrawal = %+v",jobs)}
		env.svc.mu.Lock();withdrawals:=len(env.svc.withdrawals);pcs:=len(env.svc.printPCs);env.svc.mu.Unlock()
		if withdrawals!=0||pcs!=3{t.Fatalf("failed withdrawal changed memory: withdrawals=%d pcs=%d",withdrawals,pcs)}
		env.svc.savePrintPCsHook=nil
		resp,_=env.doForm(http.MethodPost,"/admin/print-pcs/"+paired.PrintPCID+"/withdraw",cookie,url.Values{"csrf":{csrf}})
		if resp.StatusCode!=http.StatusSeeOther{t.Fatalf("withdraw retry status %d",resp.StatusCode)}
		if status:=pcHeartbeat(t,env,paired.Token,paired.PrintPCID);status!=http.StatusUnauthorized{t.Fatalf("token after withdrawal status %d, want 401",status)}
		if jobs:=env.jobsFor("member-001");len(jobs)!=1||jobs[0].State!=protocol.StateFailed||jobs[0].Detail!="printer removed"{t.Fatalf("job after withdrawal = %+v",jobs)}
	})
	t.Run("job save failure after revocation",func(t *testing.T){
		env:=newTestEnv(t,nil);code,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
		w:=pairExchange(t,env,code,"192.0.2.93:2");var paired pairResponse
		if w.Code!=http.StatusOK||json.Unmarshal(w.Body.Bytes(),&paired)!=nil{t.Fatalf("pair status %d",w.Code)}
		when:=time.Date(2027,1,2,12,0,0,0,time.UTC);env.svc.now=func()time.Time{return when}
		env.uploadOK(env.memberCookieAt("member-001",when,"harbour-front"),uploadOpts{printer:"harbour-front",copies:"1",color:"true",paper:"A4",pdf:makeTestPDF(1)})
		env.svc.saveJobHook=func(*JobRecord)error{return errors.New("injected job write failure")}
		cookie,csrf:=env.adminLogin()
		resp,_:=env.doForm(http.MethodPost,"/admin/print-pcs/"+paired.PrintPCID+"/withdraw",cookie,url.Values{"csrf":{csrf}})
		if resp.StatusCode!=http.StatusSeeOther{t.Fatalf("withdraw status %d, want 303",resp.StatusCode)}
		if status:=pcHeartbeat(t,env,paired.Token,paired.PrintPCID);status!=http.StatusUnauthorized{t.Fatalf("token after withdrawal status %d, want 401",status)}
		if files:=env.jobFiles();len(files)!=1{t.Fatalf("files after failed job save = %d, want 1",len(files))}
		resp,job,_:=env.claim(testPCFrontToken,"harbour-front-pc",0)
		if resp.StatusCode!=http.StatusNoContent||job!=nil{t.Fatalf("other PC claim status %d, want 204",resp.StatusCode)}
		resp,body:=env.do(http.MethodGet,"/admin",cookie,nil,nil,"")
		if resp.StatusCode!=http.StatusOK||!strings.Contains(string(body),"Detail: printer removed"){t.Fatalf("admin queue missing printer removed: %s",body)}
		restarted:=newTestEnvInDir(t,env.dir,nil)
		jobs:=restarted.jobsFor("member-001")
		if len(jobs)!=1||jobs[0].State!=protocol.StateFailed||jobs[0].Detail!="printer removed"||jobs[0].FileID!=""{t.Fatalf("recovered job = %+v",jobs)}
		if files:=restarted.jobFiles();len(files)!=0{t.Fatalf("files after recovery = %v",files)}
		cookie2,_:=restarted.adminLogin()
		resp2,body2:=restarted.do(http.MethodGet,"/admin",cookie2,nil,nil,"")
		if resp2.StatusCode!=http.StatusOK||!strings.Contains(string(body2),"Detail: printer removed"){t.Fatalf("admin queue after restart missing printer removed: %s",body2)}
	})
	t.Run("second job save failure leaves no job claimable",func(t *testing.T){
		env:=newTestEnv(t,nil);code,_,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)}
		w:=pairExchange(t,env,code,"192.0.2.93:3");var paired pairResponse
		if w.Code!=http.StatusOK||json.Unmarshal(w.Body.Bytes(),&paired)!=nil{t.Fatalf("pair status %d",w.Code)}
		when:=time.Date(2027,1,2,12,0,0,0,time.UTC);env.svc.now=func()time.Time{return when}
		memberCookie:=env.memberCookieAt("member-001",when,"harbour-front")
		env.uploadOK(memberCookie,uploadOpts{printer:"harbour-front",pdf:makeTestPDF(1)})
		env.uploadOK(memberCookie,uploadOpts{printer:"harbour-front",pdf:makeTestPDF(1)})
		calls:=0
		env.svc.saveJobHook=func(*JobRecord)error{calls++;if calls>=2{return errors.New("injected second job write failure")};return nil}
		cookie,csrf:=env.adminLogin()
		resp,_:=env.doForm(http.MethodPost,"/admin/print-pcs/"+paired.PrintPCID+"/withdraw",cookie,url.Values{"csrf":{csrf}})
		if resp.StatusCode!=http.StatusSeeOther{t.Fatalf("withdraw status %d, want 303",resp.StatusCode)}
		jobs:=env.jobsFor("member-001");if len(jobs)!=2{t.Fatalf("jobs = %d, want 2",len(jobs))}
		for _,job:=range jobs{if job.State!=protocol.StateFailed||job.Detail!="printer removed"{t.Fatalf("job after partial failure = %+v",job)}}
		if files:=env.jobFiles();len(files)!=1{t.Fatalf("files after partial job save failure = %d, want 1",len(files))}
		resp,job,_:=env.claim(testPCFrontToken,"harbour-front-pc",0)
		if resp.StatusCode!=http.StatusNoContent||job!=nil{t.Fatalf("claim after partial failure status %d, want 204",resp.StatusCode)}
		restarted:=newTestEnvInDir(t,env.dir,nil)
		for _,job:=range restarted.jobsFor("member-001"){if job.State!=protocol.StateFailed||job.Detail!="printer removed"||job.FileID!=""{t.Fatalf("recovered job = %+v",job)}}
		if files:=restarted.jobFiles();len(files)!=0{t.Fatalf("files after recovery = %v",files)}
	})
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
