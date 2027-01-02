package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestPairingExpiryAndVersionComparison(t *testing.T) {
	env:=newTestEnv(t,nil);now:=time.Date(2027,1,2,0,0,0,0,time.UTC);env.svc.now=func()time.Time{return now}
	code,expires,err:=env.svc.issuePairing("harbour-front","front");if err!=nil{t.Fatal(err)};if !expires.Equal(now.Add(pairingLifetime)){t.Fatal("unexpected expiry")}
	now=expires
	body,_:=json.Marshal(pairRequest{Code:code,Version:"1.0.0"});r:=httptest.NewRequest(http.MethodPost,"/print-pc/v1/pair",bytes.NewReader(body));r.RemoteAddr="192.0.2.2:1234";w:=httptest.NewRecorder();env.svc.handlePair(w,r)
	if w.Code!=http.StatusNotFound{t.Fatalf("expired exchange status %d",w.Code)}
	if !numericVersionLess("1.0.9","1.1.0")||numericVersionLess("1.10.0","1.9.99"){t.Fatal("numeric version comparison is incorrect")}
}
