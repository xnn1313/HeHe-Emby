package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/library"
)

func (s *server) registerBatch9Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/items/{id}/edit", s.requireAdmin(s.getItemEdit))
	mux.HandleFunc("PUT /api/items/{id}/edit", s.requireAdmin(s.putItemEdit))
	mux.HandleFunc("POST /api/items/{id}/locks", s.requireAdmin(s.setItemLock))
	mux.HandleFunc("POST /api/items/{id}/images/remote", s.requireAdmin(s.addRemoteImage))
	mux.HandleFunc("POST /api/items/{id}/images/upload", s.requireAdmin(s.uploadItemImage))
	mux.HandleFunc("DELETE /api/items/{id}/images/{imageId}", s.requireAdmin(s.deleteItemImage))
	mux.HandleFunc("POST /api/items/{id}/images/{imageId}/primary", s.requireAdmin(s.primaryItemImage))
	mux.HandleFunc("GET /api/items/{id}/delete-preview", s.requireAuth(s.deletePreview))
	mux.HandleFunc("POST /api/items/{id}/delete", s.requireAuth(s.executeDelete))
	mux.HandleFunc("POST /api/items/delete-preview", s.requireAuth(s.multiDeletePreview))
	mux.HandleFunc("POST /api/items/delete", s.requireAuth(s.multiDelete))
	mux.HandleFunc("POST /api/items/{id}/scan", s.requireAdmin(s.scanItem))
	mux.HandleFunc("POST /api/items/{id}/refresh", s.requireAdmin(s.refreshItem))
	mux.HandleFunc("GET /api/items/{id}/theintrodb", s.requireAdmin(s.theIntroDB))
	mux.HandleFunc("POST /api/me/resume/{id}/hide", s.requireAuth(s.hideResume))
	mux.HandleFunc("POST /api/me/resume/{id}/unhide", s.requireAuth(s.unhideResume))
	mux.HandleFunc("GET /api/me/resume/hidden", s.requireAuth(s.hiddenResume))
	mux.HandleFunc("PUT /api/people/{id}", s.requireAdmin(s.putPerson))
	mux.HandleFunc("POST /api/people/{id}/avatar", s.requireAdmin(s.personAvatar))
	mux.HandleFunc("DELETE /api/people/{id}/avatar", s.requireAdmin(s.deletePersonAvatar))
}
func pathID9(r *http.Request, name string) int64 { id,_:=strconv.ParseInt(r.PathValue(name),10,64); return id }

func (s *server) getItemEdit(w http.ResponseWriter, r *http.Request) {
	id:=pathID9(r,"id")
	d,err:=s.deps.Library.GetItem(id,0); if err!=nil{writeJSON(w,404,map[string]string{"error":"item not found"});return}
	locks,_:=s.deps.Library.ItemLocks(id)
	images,_:=s.deps.Library.ItemImages(id)
	lib,_:=s.deps.Library.GetLibrary(d.LibraryID)
	readonly:=lib!=nil&&(lib.Mode=="readonly"||lib.Options.MetadataMode=="readonly")
	writeJSON(w,200,map[string]any{"item":d,"locks":locks.List(),"lockable_fields":library.LockableFields,"images":images,"readonly":readonly})
}
func (s *server) putItemEdit(w http.ResponseWriter, r *http.Request) {
	id:=pathID9(r,"id"); var e library.EditItem
	if err:=json.NewDecoder(r.Body).Decode(&e);err!=nil{writeJSON(w,400,map[string]string{"error":"bad json"});return}
	locks,readonly,err:=s.deps.Library.UpdateItemMetadata(id,currentUser(r).ID,e)
	if err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
	s.emit(activity.TypeItemUpdated,"",actorName(r),"item:"+strconv.FormatInt(id,10),map[string]any{"item_id":id,"name":e.Name})
	writeJSON(w,200,map[string]any{"status":"saved","locks":locks.List(),"readonly":readonly,"nfo_written":!readonly})
}
func (s *server) setItemLock(w http.ResponseWriter, r *http.Request) {
	var req struct{Field string `json:"field"`; Locked bool `json:"locked"`}
	json.NewDecoder(r.Body).Decode(&req)
	if err:=s.deps.Library.SetItemLock(pathID9(r,"id"),req.Field,req.Locked,currentUser(r).ID);err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
	locks,_:=s.deps.Library.ItemLocks(pathID9(r,"id"))
	writeJSON(w,200,map[string]any{"locks":locks.List()})
}
func (s *server) saveUpload(r *http.Request, sub string) (string,error){
	f,hdr,err:=r.FormFile("file"); if err!=nil{return "",err}; defer f.Close()
	ext:=strings.ToLower(filepath.Ext(hdr.Filename))
	if ext!=".jpg"&&ext!=".jpeg"&&ext!=".png"&&ext!=".webp"{return "",fmt.Errorf("image must be jpg/png/webp")}
	dir:=filepath.Join(s.deps.Library.MetadataDir,sub); os.MkdirAll(dir,0755)
	path:=filepath.Join(dir,fmt.Sprintf("%d%s",time.Now().UnixNano(),ext))
	out,err:=os.Create(path); if err!=nil{return "",err}; defer out.Close()
	if _,err:=io.Copy(out,io.LimitReader(f,20<<20));err!=nil{return "",err}
	return path,nil
}
func (s *server) addRemoteImage(w http.ResponseWriter, r *http.Request) {
	var req struct{Type string `json:"type"`; URL string `json:"url"`}
	json.NewDecoder(r.Body).Decode(&req)
	if !strings.HasPrefix(req.URL,"http://")&&!strings.HasPrefix(req.URL,"https://"){writeJSON(w,400,map[string]string{"error":"url must be http(s)"});return}
	id,err:=s.deps.Library.AddItemImage(pathID9(r,"id"),req.Type,req.URL)
	if err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
	writeJSON(w,200,map[string]any{"id":id})
}
func (s *server) uploadItemImage(w http.ResponseWriter, r *http.Request) {
	typ:=r.FormValue("type"); if typ==""{typ="Primary"}
	path,err:=s.saveUpload(r,fmt.Sprint(pathID9(r,"id")))
	if err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
	id,err:=s.deps.Library.AddItemImage(pathID9(r,"id"),typ,path)
	if err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
	writeJSON(w,200,map[string]any{"id":id})
}
func (s *server) deleteItemImage(w http.ResponseWriter, r *http.Request) {
	if err:=s.deps.Library.DeleteItemImage(pathID9(r,"id"),pathID9(r,"imageId"));err!=nil{writeJSON(w,404,map[string]string{"error":err.Error()});return}
	w.WriteHeader(204)
}
func (s *server) primaryItemImage(w http.ResponseWriter, r *http.Request) {
	if err:=s.deps.Library.SetPrimaryImage(pathID9(r,"id"),pathID9(r,"imageId"));err!=nil{writeJSON(w,404,map[string]string{"error":err.Error()});return}
	writeJSON(w,200,map[string]string{"status":"primary"})
}
func parseFileIDs(sv string) []int64 { var out []int64; for _,p:=range strings.Split(sv,","){if id,err:=strconv.ParseInt(strings.TrimSpace(p),10,64);err==nil&&id>0{out=append(out,id)}}; return out }
func (s *server) canDelete(w http.ResponseWriter,r *http.Request,id int64) bool {
	if !s.requireVisibleItem(w,currentUser(r),id){return false}
	libID,err:=s.deps.Library.ItemLibraryID(id)
	if err!=nil||!currentUser(r).CanDeleteInLibrary(libID){writeJSON(w,403,map[string]string{"error":"deletion not allowed"});return false}
	return true
}
func (s *server) deletePreview(w http.ResponseWriter, r *http.Request) {
	id:=pathID9(r,"id"); if !s.canDelete(w,r,id){return}
	mode:=library.DeleteMode(r.URL.Query().Get("mode")); if mode==""{mode=library.DeleteNormal}
	plan,err:=s.deps.Library.DeletePlanFor(id,mode,parseFileIDs(r.URL.Query().Get("file_ids")))
	if err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
	writeJSON(w,200,plan)
}
func (s *server) executeDelete(w http.ResponseWriter, r *http.Request) {
	id:=pathID9(r,"id"); if !s.canDelete(w,r,id){return}
	var req struct{Mode library.DeleteMode `json:"mode"`; FileIDs []int64 `json:"file_ids"`; Confirm bool `json:"confirm"`}
	json.NewDecoder(r.Body).Decode(&req)
	if !req.Confirm{writeJSON(w,400,map[string]string{"error":"confirm required"});return}
	if req.Mode==""{req.Mode=library.DeleteNormal}
	plan,err:=s.deps.Library.ExecuteDeletePlan(id,req.Mode,req.FileIDs)
	if err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
	s.emit(activity.TypeItemDeleted,"",actorName(r),"item:"+strconv.FormatInt(id,10),map[string]any{"item_id":id,"deep":req.Mode==library.DeleteDeep})
	writeJSON(w,200,map[string]any{"status":"deleted","plan":plan})
}
type multiReq struct{IDs []int64 `json:"ids"`; Mode library.DeleteMode `json:"mode"`; Confirm bool `json:"confirm"`}
func (s *server) multiPlans(w http.ResponseWriter,r *http.Request,req multiReq) ([]*library.DeletePlan,bool){
	if req.Mode==""{req.Mode=library.DeleteNormal}
	var plans []*library.DeletePlan
	for _,id:=range req.IDs{
		if !s.canDelete(w,r,id){return nil,false}
		p,err:=s.deps.Library.DeletePlanFor(id,req.Mode,nil)
		if err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return nil,false}
		plans=append(plans,p)
	}
	return plans,true
}
func (s *server) multiDeletePreview(w http.ResponseWriter, r *http.Request) {
	var req multiReq; json.NewDecoder(r.Body).Decode(&req)
	plans,ok:=s.multiPlans(w,r,req); if !ok{return}
	var bytes int64; var files,watch int
	for _,p:=range plans{bytes+=p.TotalBytes;files+=len(p.Files);watch+=p.WatchRecords}
	writeJSON(w,200,map[string]any{"plans":plans,"total_bytes":bytes,"file_count":files,"watch_records":watch,"item_count":len(plans)})
}
func (s *server) multiDelete(w http.ResponseWriter, r *http.Request) {
	var req multiReq; json.NewDecoder(r.Body).Decode(&req)
	if !req.Confirm{writeJSON(w,400,map[string]string{"error":"confirm required"});return}
	if _,ok:=s.multiPlans(w,r,req);!ok{return}
	if req.Mode==""{req.Mode=library.DeleteNormal}
	for _,id:=range req.IDs{
		if _,err:=s.deps.Library.ExecuteDeletePlan(id,req.Mode,nil);err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
		s.emit(activity.TypeItemDeleted,"",actorName(r),"item:"+strconv.FormatInt(id,10),map[string]any{"item_id":id,"deep":req.Mode==library.DeleteDeep})
	}
	writeJSON(w,200,map[string]any{"status":"deleted","count":len(req.IDs)})
}
func (s *server) scanItem(w http.ResponseWriter, r *http.Request) {
	id:=pathID9(r,"id"); d,err:=s.deps.Library.GetItem(id,0); if err!=nil{writeJSON(w,404,map[string]string{"error":"item not found"});return}
	dir:=d.Path; if fi,err:=os.Stat(dir);err==nil&&!fi.IsDir(){dir=filepath.Dir(dir)}
	scan,err:=s.deps.Library.ScanLibraryPath(d.LibraryID,dir)
	if err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
	writeJSON(w,200,map[string]any{"status":scan.Status,"added":scan.Added,"updated":scan.Updated,"removed":scan.Removed})
}
func (s *server) refreshItem(w http.ResponseWriter, r *http.Request) {
	id:=pathID9(r,"id")
	var req struct{Kind string `json:"kind"`; Mode string `json:"mode"`}
	json.NewDecoder(r.Body).Decode(&req)
	force:=req.Mode=="force"||req.Mode=="full"
	switch req.Kind{
	case "metadata","images":
		res,err:=s.deps.Scrape.ScrapeItem(id,force)
		if err!=nil{writeJSON(w,502,map[string]string{"error":err.Error()});return}
		writeJSON(w,200,res)
	case "mediainfo":
		d,err:=s.deps.Library.GetItem(id,0); if err!=nil{writeJSON(w,404,map[string]string{"error":"item not found"});return}
		ok:=0; for _,f:=range d.Files{if s.deps.Scrape.ProbeFile(f){ok++}}
		writeJSON(w,200,map[string]any{"probed":ok,"files":len(d.Files)})
	default:
		writeJSON(w,400,map[string]string{"error":"kind must be metadata|images|mediainfo"})
	}
}
func (s *server) theIntroDB(w http.ResponseWriter, r *http.Request) {
	writeJSON(w,200,map[string]any{"enabled":false,"status":"shelved","message":"TheIntroDB 已搁置（命中率低），未启用查询"})
}
func (s *server) hideResume(w http.ResponseWriter, r *http.Request) {
	if err:=s.deps.Library.HideResume(currentUser(r).ID,pathID9(r,"id"));err!=nil{writeErr(w,err);return}
	writeJSON(w,200,map[string]string{"status":"hidden"})
}
func (s *server) unhideResume(w http.ResponseWriter, r *http.Request) {
	if err:=s.deps.Library.UnhideResume(currentUser(r).ID,pathID9(r,"id"));err!=nil{writeErr(w,err);return}
	writeJSON(w,200,map[string]string{"status":"restored"})
}
func (s *server) hiddenResume(w http.ResponseWriter, r *http.Request) {
	items,err:=s.deps.Library.HiddenResumeItems(currentUser(r).ID)
	if err!=nil{writeErr(w,err);return}
	writeJSON(w,200,map[string]any{"items":items})
}
func (s *server) putPerson(w http.ResponseWriter, r *http.Request) {
	var e library.EditPersonInfo; json.NewDecoder(r.Body).Decode(&e)
	if err:=s.deps.Library.UpdatePerson(pathID9(r,"id"),e);err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
	writeJSON(w,200,map[string]string{"status":"saved"})
}
func (s *server) personAvatar(w http.ResponseWriter, r *http.Request) {
	id:=pathID9(r,"id")
	if strings.Contains(r.Header.Get("Content-Type"),"multipart") {
		path,err:=s.saveUpload(r,"people")
		if err!=nil{writeJSON(w,400,map[string]string{"error":err.Error()});return}
		s.deps.Library.SetPersonImage(id,path); writeJSON(w,200,map[string]string{"status":"saved","source":"upload"}); return
	}
	var req struct{Source string `json:"source"`; URL string `json:"url"`}
	json.NewDecoder(r.Body).Decode(&req)
	switch req.Source{
	case "remote":
		if !strings.HasPrefix(req.URL,"http"){writeJSON(w,400,map[string]string{"error":"url required"});return}
		s.deps.Library.SetPersonImage(id,req.URL)
	case "tmdb":
		p,err:=s.deps.Library.GetPerson(id); if err!=nil||p.TmdbID==""{writeJSON(w,400,map[string]string{"error":"person has no TMDB id"});return}
		// Re-scrape one linked item to refresh profile image from TMDB.
		items,_:=s.deps.Library.PersonItems(id)
		if len(items)==0{writeJSON(w,400,map[string]string{"error":"no linked item to refresh from"});return}
		if _,err:=s.deps.Scrape.ScrapeItem(items[0].ID,true);err!=nil{writeJSON(w,502,map[string]string{"error":err.Error()});return}
	default:
		writeJSON(w,400,map[string]string{"error":"source must be tmdb|remote or multipart upload"});return
	}
	writeJSON(w,200,map[string]string{"status":"saved","source":req.Source})
}
func (s *server) deletePersonAvatar(w http.ResponseWriter, r *http.Request) {
	s.deps.Library.SetPersonImage(pathID9(r,"id"),""); w.WriteHeader(204)
}
