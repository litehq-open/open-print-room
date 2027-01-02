package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const latestPrintPCVersion = "1.0.0"
const pairingLifetime = 15 * time.Minute

type pairingRecord struct {
	Hash string `json:"hash"`
	Expires time.Time `json:"expires"`
	Used bool `json:"used"`
	Printer string `json:"printer,omitempty"`
	Label string `json:"label,omitempty"`
}
type pairRequest struct { Code string `json:"code"`; Version string `json:"version"`; Queue string `json:"queue"`; PrinterName string `json:"printer_name"`; Color bool `json:"color"` }
type pairResponse struct { PrintPCID string `json:"print_pc_id"`; PrinterID string `json:"printer_id"`; PrinterName string `json:"printer_name"`; Token string `json:"token"` }

func (s *Service) loadPairings() error {
	pcsData, pcsErr := os.ReadFile(filepath.Join(s.dataDir, "print_pcs.json"))
	if pcsErr == nil { var stored []PrintPCConfig; if err := json.Unmarshal(pcsData, &stored); err != nil { return err }; known:=map[string]bool{}; for _,pc:=range s.printPCs {known[pc.ID]=true}; for _,pc:=range stored { if !known[pc.ID] { s.printPCs=append(s.printPCs,pc) } else { for i:=range s.printPCs { if s.printPCs[i].ID==pc.ID { s.printPCs[i].Version=pc.Version; s.printPCs[i].LastSeen=pc.LastSeen } } } } } else if !os.IsNotExist(pcsErr) { return pcsErr }
	data, err := os.ReadFile(filepath.Join(s.dataDir, "pairing.json")); var rows []pairingRecord; if os.IsNotExist(err) { err=nil } else if err != nil { return err } else if err = json.Unmarshal(data, &rows); err != nil { return err }
	now:=s.now(); for _,row:=range rows { if now.Before(row.Expires) { s.pairings=append(s.pairings,row) } }; if len(s.pairings)!=len(rows) { if err:=s.savePairingsLocked(); err!=nil { return err } }
	for _, pc := range s.printPCs { if pc.Paired && pc.CreatedPrinter { if p, ok := s.printersByID[pc.Printer]; !ok { p = protocol.Printer{ID:pc.Printer, Name:pc.PrinterName, Paper:[]string{protocol.PaperA4}, Color:pc.PrinterColor, PDFDirect:true}; s.printersByID[p.ID]=p; s.printers=append(s.printers,p) } } }
	return nil
}
func (s *Service) savePairingsLocked() error { b,e:=json.MarshalIndent(s.pairings,"","  "); if e!=nil{return e}; return atomicWriteFile(filepath.Join(s.dataDir,"pairing.json"),b) }
func (s *Service) savePrintPCsLocked() error { b,e:=json.MarshalIndent(s.printPCs,"","  "); if e!=nil{return e}; return atomicWriteFile(filepath.Join(s.dataDir,"print_pcs.json"),b) }
func hashPairCode(code string) string { h:=sha256.Sum256([]byte(code)); return hex.EncodeToString(h[:]) }
func displayPairCode(code string) string { var b strings.Builder; for i:=0;i<len(code);i+=4 { if i>0 { b.WriteByte('-') }; end:=i+4; if end>len(code){end=len(code)}; b.WriteString(code[i:end]) }; return b.String() }
func randomPairSecret() (string,error) { b:=make([]byte,16); if _,e:=rand.Read(b); e!=nil{return "",e}; return hex.EncodeToString(b),nil }
func (s *Service) issuePairing(printer,label string) (string,time.Time,error) {
	code,e:=randomPairSecret(); if e!=nil{return "",time.Time{},e}; s.mu.Lock(); defer s.mu.Unlock()
	now:=s.now(); keep:=s.pairings[:0]; for _,p:=range s.pairings { if now.Before(p.Expires) {keep=append(keep,p)} }; s.pairings=keep
	if len(s.pairings)>=32{return "",time.Time{},os.ErrInvalid}; rec:=pairingRecord{Hash:hashPairCode(code),Expires:now.Add(pairingLifetime),Printer:printer,Label:label}; s.pairings=append(s.pairings,rec)
	if e=s.savePairingsLocked(); e!=nil{s.pairings=s.pairings[:len(s.pairings)-1]; return "",time.Time{},e}; return code,rec.Expires,nil
}
func (s *Service) handlePair(w http.ResponseWriter,r *http.Request) {
	if r.Method!=http.MethodPost {writeMethodNotAllowedAPI(w);return}; ip,_,_:=net.SplitHostPort(r.RemoteAddr); if ip=="" {ip=r.RemoteAddr}
	s.mu.Lock(); now:=s.now(); cut:=now.Add(-time.Minute); hits:=s.pairFailures[ip][:0]; for _,t:=range s.pairFailures[ip] {if t.After(cut){hits=append(hits,t)}}; s.pairFailures[ip]=hits; limited:=len(hits)>=10; s.mu.Unlock(); if limited {writeError(w,429,"rate_limited","Too many attempts.");return}
	var req pairRequest; if decodeJSON(r,&req)!=nil {writeError(w,400,protocol.CodeBadRequest,"The request could not be understood.");return}
	// Always hash and compare against every record to keep unknown, expired and used responses alike.
	code:=strings.NewReplacer("-",""," ","").Replace(req.Code); hash:=hashPairCode(code); s.mu.Lock(); index:=-1; for i:=range s.pairings {if protocol.TokensEqual(hash,s.pairings[i].Hash){index=i}}
	if index<0 || s.pairings[index].Used || !now.Before(s.pairings[index].Expires) {s.pairFailures[ip]=append(s.pairFailures[ip],now);s.mu.Unlock();writeError(w,404,protocol.CodeNotFound,"This pairing code is not valid.");return}
	rec:=s.pairings[index]; printerID,printerName:=rec.Printer,""; if printerID!="" {printerName=s.printersByID[printerID].Name} else {if len(req.PrinterName)==0||len(req.PrinterName)>120||len(req.Queue)>120||strings.TrimSpace(req.PrinterName)!=req.PrinterName||strings.ContainsAny(req.PrinterName,"\r\n\t") {s.mu.Unlock();writeError(w,400,protocol.CodeBadRequest,"A printer name is required.");return}; raw,e:=randomPairSecret(); if e!=nil{s.mu.Unlock();writeError(w,500,protocol.CodeInternalError,"Something went wrong.");return}; printerID="printer-"+raw[:8]; printerName=req.PrinterName }
	token,e:=randomPairSecret(); if e!=nil{s.mu.Unlock();writeError(w,500,protocol.CodeInternalError,"Something went wrong.");return}; idRaw,e:=randomPairSecret(); if e!=nil{s.mu.Unlock();writeError(w,500,protocol.CodeInternalError,"Something went wrong.");return}; pc:=PrintPCConfig{ID:"pc-"+idRaw[:8],Printer:printerID,TokenSHA256:hashPairCode(token),Paired:true,CreatedPrinter:rec.Printer=="",PrinterName:printerName,Label:rec.Label,PrinterColor:req.Color,Version:req.Version}
	if rec.Printer=="" {p:=protocol.Printer{ID:printerID,Name:printerName,Paper:[]string{protocol.PaperA4},Color:req.Color,PDFDirect:true};s.printersByID[printerID]=p;s.printers=append(s.printers,p)}
	s.pairings[index].Used=true; if e=s.savePairingsLocked(); e!=nil { s.pairings[index].Used=false; s.mu.Unlock();writeError(w,500,protocol.CodeInternalError,"Something went wrong.");return }; s.printPCs=append(s.printPCs,pc); if e=s.savePrintPCsLocked(); e!=nil {s.printPCs=s.printPCs[:len(s.printPCs)-1];s.pairings[index].Used=false;_ = s.savePairingsLocked();if rec.Printer==""{delete(s.printersByID,printerID);s.printers=s.printers[:len(s.printers)-1]};s.mu.Unlock();writeError(w,500,protocol.CodeInternalError,"Something went wrong.");return}
	s.mu.Unlock(); writeJSON(w,200,pairResponse{pc.ID,printerID,printerName,token})
}
func numericVersionLess(a,b string) bool { as,bs:=strings.Split(a,"."),strings.Split(b,"."); for i:=0;i<len(as)||i<len(bs);i++ {var x,y int;if i<len(as){for _,c:=range as[i]{if c<'0'||c>'9'{break};x=x*10+int(c-'0')}};if i<len(bs){for _,c:=range bs[i]{if c<'0'||c>'9'{break};y=y*10+int(c-'0')}};if x!=y{return x<y}};return false }
func sortedPrintPCs(pcs []PrintPCConfig) { sort.Slice(pcs,func(i,j int)bool{return pcs[i].ID<pcs[j].ID}) }
