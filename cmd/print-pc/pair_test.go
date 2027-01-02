package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPairPrintPCExchange(t *testing.T) {
	t.Run("success writes config without printing token",func(t *testing.T){
		const token="pair-test-secret-token"
		server:=httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){if r.URL.Path!="/print-pc/v1/pair"{t.Errorf("path %q",r.URL.Path)};_ = json.NewEncoder(w).Encode(pairExchangeResponse{PrintPCID:"pc-test",PrinterID:"printer-test",PrinterName:"Desk",Token:token})}));defer server.Close()
		dir:=t.TempDir();caPath:=filepath.Join(dir,"ca.pem");if err:=os.WriteFile(caPath,pem.EncodeToMemory(&pem.Block{Type:"CERTIFICATE",Bytes:server.Certificate().Raw}),0600);err!=nil{t.Fatal(err)}
		configPath:=filepath.Join(dir,"nested","config.json");initial:=Config{CAFile:caPath,TimeoutMinutes:8,PollSeconds:12};data,_:=json.Marshal(initial);if err:=os.WriteFile(configPath,data,0600);err!=nil{t.Fatal(err)}
		old:=os.Stdout;r,w,err:=os.Pipe();if err!=nil{t.Fatal(err)};os.Stdout=w
		callErr:=pairPrintPC(context.Background(),server.URL,"23456-789AB",configPath,"Local queue","Desk",true)
		_ = w.Close();os.Stdout=old;out,_:=io.ReadAll(r);_ = r.Close()
		if callErr!=nil{t.Fatal(callErr)};if strings.Contains(string(out),token){t.Fatalf("stdout revealed token: %s",out)}
		cfg,err:=LoadConfig(configPath);if err!=nil{t.Fatal(err)};if cfg.Token!=token||cfg.PrintPCID!="pc-test"||cfg.PrinterID!="printer-test"||cfg.Queue!="Local queue"{t.Fatalf("saved config = %+v",cfg)}
	})
	for _,status:=range []int{http.StatusNotFound,http.StatusTooManyRequests}{t.Run(http.StatusText(status),func(t *testing.T){
		server:=httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){http.Error(w,"private detail",status)}));defer server.Close()
		dir:=t.TempDir();caPath:=filepath.Join(dir,"ca.pem");_ = os.WriteFile(caPath,pem.EncodeToMemory(&pem.Block{Type:"CERTIFICATE",Bytes:server.Certificate().Raw}),0600)
		configPath:=filepath.Join(dir,"config.json");original:=[]byte(`{"service_url":"https://kept.example","print_pc_id":"kept-pc","token":"kept-token","queue":"Kept","printer_id":"kept-printer","temp_dir":"/tmp/kept","timeout_minutes":9,"poll_seconds":9}`);if err:=os.WriteFile(configPath,original,0600);err!=nil{t.Fatal(err)}
		err:=pairPrintPC(context.Background(),server.URL,"bad",configPath,"","",false);if err==nil{t.Fatal("pairing failure returned nil")};if strings.Contains(err.Error(),"private detail")||strings.Contains(err.Error(),"token"){t.Fatalf("error leaked server detail: %v",err)}
		after,readErr:=os.ReadFile(configPath);if readErr!=nil||string(after)!=string(original){t.Fatalf("config changed on failure: %s %v",after,readErr)}
	})}
}
