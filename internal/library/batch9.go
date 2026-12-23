package library

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// --- field locks storage ---
func (s *Service) ItemLocks(itemID int64) (LockSet, error) {
	rows, err := s.db().Query(`SELECT field FROM item_locks WHERE item_id=?`, itemID)
	if err != nil { return nil, err }
	defer rows.Close()
	out := LockSet{}
	for rows.Next() { var f string; if err := rows.Scan(&f); err == nil { out[f] = true } }
	return out, rows.Err()
}
func (s *Service) SetItemLock(itemID int64, field string, locked bool, by int64) error {
	if !lockable[field] { return fmt.Errorf("unknown lockable field %q", field) }
	if locked {
		_, err := s.db().Exec(`INSERT INTO item_locks(item_id,field,locked_by,locked_at) VALUES (?,?,?,?) ON CONFLICT(item_id,field) DO UPDATE SET locked_by=excluded.locked_by,locked_at=excluded.locked_at`, itemID, field, by, time.Now().Unix())
		return err
	}
	_, err := s.db().Exec(`DELETE FROM item_locks WHERE item_id=? AND field=?`, itemID, field)
	return err
}

// --- edit metadata ---
type EditPerson struct {
	ID int64 `json:"id,omitempty"`; Name string `json:"name"`; Role string `json:"role"`; Character string `json:"character"`
	TmdbID string `json:"tmdb_id,omitempty"`; ImdbID string `json:"imdb_id,omitempty"`
}
type EditItem struct {
	Name string `json:"name"`; OriginalName string `json:"original_name"`; SortName string `json:"sort_name"`
	Year int `json:"year"`; Overview string `json:"overview"`; Tagline string `json:"tagline"`
	Rating float64 `json:"rating"`; OfficialRating string `json:"official_rating"`
	RuntimeMinutes int `json:"runtime_minutes"`; PremiereDate string `json:"premiere_date"`
	EndDate string `json:"end_date"`; Status string `json:"status"`
	Genres []string `json:"genres"`; Studios []string `json:"studios"`; Tags []string `json:"tags"`
	People []EditPerson `json:"people"`; ProviderIDs map[string]string `json:"provider_ids"`
	AutoLock *bool `json:"auto_lock,omitempty"`
}
var (
	reNumeric = regexp.MustCompile(`^[0-9]+$`)
	reImdb = regexp.MustCompile(`^(tt|nm)[0-9]+$`)
	reDate = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)
func ValidateProviderIDs(ids map[string]string) error {
	for k, v := range ids {
		k = strings.ToLower(strings.TrimSpace(k)); v = strings.TrimSpace(v)
		if k == "" || v == "" { continue }
		switch k {
		case "tmdb", "tvdb", "douban":
			if !reNumeric.MatchString(v) { return fmt.Errorf("provider_ids.%s must be numeric", k) }
		case "imdb":
			if !reImdb.MatchString(v) { return fmt.Errorf("provider_ids.imdb must start with tt or nm followed by digits") }
		}
	}
	return nil
}
func cleanList(in []string) []string {
	out := []string{}; seen := map[string]bool{}
	for _, x := range in { x = strings.TrimSpace(x); if x != "" && !seen[x] { seen[x]=true; out=append(out,x) } }
	return out
}
func (s *Service) UpdateItemMetadata(itemID, by int64, e EditItem) (LockSet, bool, error) {
	if strings.TrimSpace(e.Name) == "" { return nil,false,fmt.Errorf("name required") }
	if e.Year < 0 || e.Year > 3000 || e.Rating < 0 || e.Rating > 10 || e.RuntimeMinutes < 0 {
		return nil,false,fmt.Errorf("year/rating/runtime out of range")
	}
	for _, d := range []string{e.PremiereDate, e.EndDate} {
		if d != "" && !reDate.MatchString(d) { return nil,false,fmt.Errorf("date must be YYYY-MM-DD") }
	}
	if err := ValidateProviderIDs(e.ProviderIDs); err != nil { return nil,false,err }
	before, err := s.GetItem(itemID, 0); if err != nil { return nil,false,err }
	ids := map[string]string{}
	for k,v := range e.ProviderIDs { k=strings.ToLower(strings.TrimSpace(k)); v=strings.TrimSpace(v); if k!=""&&v!="" { ids[k]=v } }
	_, err = s.db().Exec(`UPDATE items SET name=?,original_name=?,sort_name=?,year=?,overview=?,tagline=?,rating=?,official_rating=?,runtime_minutes=?,premiere_date=?,end_date=?,status=?,tmdb_id=?,imdb_id=?,douban_id=?,provider_ids=?,updated_at=? WHERE id=?`,
		e.Name,e.OriginalName,e.SortName,e.Year,e.Overview,e.Tagline,e.Rating,e.OfficialRating,e.RuntimeMinutes,e.PremiereDate,e.EndDate,e.Status,ids["tmdb"],ids["imdb"],ids["douban"],providerIDsJSON(ids),time.Now().Unix(),itemID)
	if err != nil { return nil,false,err }
	// tags by kind
	for kind, list := range map[string][]string{"genre":cleanList(e.Genres),"studio":cleanList(e.Studios),"tag":cleanList(e.Tags)} {
		s.db().Exec(`DELETE FROM item_tags WHERE item_id=? AND tag_id IN (SELECT id FROM tags WHERE kind=?)`, itemID, kind)
		for _, n := range list { s.linkTag(itemID, kind, n) }
	}
	// people replace preserving order
	s.db().Exec(`DELETE FROM item_people WHERE item_id=?`, itemID)
	for i,p := range e.People {
		if strings.TrimSpace(p.Name)=="" { continue }
		role:=p.Role; if role=="" { role="Actor" }
		pid:=p.ID
		if pid==0 {
			pid,err=s.UpsertPersonWithProviderIDs(p.Name, map[string]string{"tmdb":p.TmdbID,"imdb":p.ImdbID})
			if err!=nil { continue }
		}
		s.db().Exec(`INSERT INTO item_people(item_id,person_id,role,character_name,sort_order) VALUES (?,?,?,?,?) ON CONFLICT DO NOTHING`,itemID,pid,role,p.Character,i)
	}
	locks,_ := s.ItemLocks(itemID)
	auto := e.AutoLock==nil || *e.AutoLock
	if auto {
		bmap:=map[string]any{"name":before.Name,"originalName":before.OriginalName,"overview":before.Overview,"tagline":before.Tagline,"premiereDate":before.PremiereDate,"endDate":before.EndDate,"communityRating":before.Rating,"officialRating":before.OfficialRating,"runtime":before.RuntimeMinutes,"productionYear":before.Year,"providerIds":before.ProviderIDs}
		amap:=map[string]any{"name":e.Name,"originalName":e.OriginalName,"overview":e.Overview,"tagline":e.Tagline,"premiereDate":e.PremiereDate,"endDate":e.EndDate,"communityRating":e.Rating,"officialRating":e.OfficialRating,"runtime":e.RuntimeMinutes,"productionYear":e.Year,"providerIds":ids}
		for _,f := range locks.LockChanged(bmap,amap) { s.SetItemLock(itemID,f,true,by) }
		locks,_=s.ItemLocks(itemID)
	}
	lib,_:=s.GetLibrary(before.LibraryID)
	readonly := lib!=nil && (lib.Mode=="readonly" || lib.Options.MetadataMode=="readonly")
	if !readonly { _ = s.WriteNFOForItem(itemID) }
	return locks, readonly, nil
}

// --- images ---
func (s *Service) ItemImages(itemID int64) ([]ItemImage,error){
	rows,err:=s.db().Query(`SELECT id,item_id,type,path,sort_order FROM item_images WHERE item_id=? ORDER BY type,sort_order,id`,itemID)
	if err!=nil{return nil,err}; defer rows.Close(); out:=[]ItemImage{}
	for rows.Next(){var im ItemImage; if err:=rows.Scan(&im.ID,&im.ItemID,&im.Type,&im.Path,&im.SortOrder);err==nil{out=append(out,im)}}
	return out,rows.Err()
}
func ValidImageType(t string) bool { return t=="Primary"||t=="Backdrop"||t=="Thumb"||t=="Logo" }
func (s *Service) AddItemImage(itemID int64, typ, path string) (int64,error){
	if !ValidImageType(typ){return 0,fmt.Errorf("bad image type")}
	var n int; s.db().QueryRow(`SELECT COUNT(*) FROM item_images WHERE item_id=? AND type=?`,itemID,typ).Scan(&n)
	return s.db().Insert(`INSERT INTO item_images(item_id,type,path,sort_order) VALUES (?,?,?,?) ON CONFLICT(item_id,type,path) DO NOTHING`,itemID,typ,path,n)
}
func (s *Service) DeleteItemImage(itemID,imageID int64) error {
	var path string; err:=s.db().QueryRow(`SELECT path FROM item_images WHERE id=? AND item_id=?`,imageID,itemID).Scan(&path)
	if err!=nil{return err}
	if _,err:=s.db().Exec(`DELETE FROM item_images WHERE id=?`,imageID);err!=nil{return err}
	if s.MetadataDir!="" && strings.HasPrefix(filepath.Clean(path),filepath.Clean(s.MetadataDir)+string(filepath.Separator)) { os.Remove(path) }
	return nil
}
func (s *Service) SetPrimaryImage(itemID,imageID int64) error {
	var typ string; err:=s.db().QueryRow(`SELECT type FROM item_images WHERE id=? AND item_id=?`,imageID,itemID).Scan(&typ)
	if err!=nil{return err}
	s.db().Exec(`UPDATE item_images SET sort_order=sort_order+1 WHERE item_id=? AND type=?`,itemID,typ)
	_,err=s.db().Exec(`UPDATE item_images SET sort_order=0 WHERE id=?`,imageID); return err
}

// --- delete preview / execute ---
type DeletePlan struct {
	DeletePreview
	ItemID int64 `json:"item_id"`; Name string `json:"name"`; WatchRecords int `json:"watch_records"`
	FileIDs []int64 `json:"file_ids"`; Readonly bool `json:"readonly"`
}
func (s *Service) collectFiles(itemID int64) (*ItemDetail,[]ItemFile,error){
	d,err:=s.GetItem(itemID,0); if err!=nil{return nil,nil,err}
	files:=append([]ItemFile{},d.Files...)
	var walk func(Item)
	walk=func(it Item){cd,err:=s.GetItem(it.ID,0); if err!=nil{return}; files=append(files,cd.Files...); for _,c:=range cd.Children{walk(c)}}
	for _,c:=range d.Children{walk(c)}
	return d,files,nil
}
func (s *Service) DeletePlanFor(itemID int64, mode DeleteMode, fileIDs []int64) (*DeletePlan,error){
	d,files,err:=s.collectFiles(itemID); if err!=nil{return nil,err}
	lib,err:=s.GetLibrary(d.LibraryID); if err!=nil{return nil,err}
	sel:=map[int64]bool{}; for _,id:=range fileIDs{sel[id]=true}
	var versions []VersionFile; var chosen []int64
	for _,f:=range files{
		if len(sel)>0 && !sel[f.ID]{continue}
		p:=f.Path; size:=f.Size
		versions=append(versions,VersionFile{Path:p,Size:size}); chosen=append(chosen,f.ID)
		if f.IsStrm && f.StrmTarget!="" && !isHTTPURL(f.StrmTarget){
			var sz int64; if st,err:=os.Stat(f.StrmTarget);err==nil{sz=st.Size()}
			versions=append(versions,VersionFile{Path:f.StrmTarget,Size:sz})
		}
	}
	pv,err:=PreviewDelete(mode,versions,lib.Paths); if err!=nil{return nil,err}
	var watch int; s.db().QueryRow(`SELECT COUNT(*) FROM user_data WHERE item_id=? OR item_id IN (SELECT id FROM items WHERE parent_id=? OR series_id=?)`,itemID,itemID,itemID).Scan(&watch)
	return &DeletePlan{DeletePreview:pv,ItemID:itemID,Name:d.Name,WatchRecords:watch,FileIDs:chosen,Readonly:lib.Mode=="readonly"||lib.Options.MetadataMode=="readonly"},nil
}
func (s *Service) ExecuteDeletePlan(itemID int64, mode DeleteMode, fileIDs []int64) (*DeletePlan,error){
	plan,err:=s.DeletePlanFor(itemID,mode,fileIDs); if err!=nil{return nil,err}
	if mode==DeleteDeep && plan.Readonly { return nil,fmt.Errorf("readonly library: deep delete refused") }
	// selected versions only: remove those files + file rows, keep item if others remain
	if len(fileIDs)>0 {
		_,files,_:=s.collectFiles(itemID)
		if len(fileIDs)<len(files){
			for _,vf:=range plan.Files{os.Remove(vf.Path); os.Remove(filepath.Dir(vf.Path))}
			for _,fid:=range fileIDs{s.db().Exec(`DELETE FROM item_files WHERE id=?`,fid)}
			return plan,nil
		}
	}
	if _,err:=s.db().Exec(`DELETE FROM items WHERE id=?`,itemID);err!=nil{return nil,err}
	if mode==DeleteDeep{
		for _,vf:=range plan.Files{os.Remove(vf.Path); os.Remove(filepath.Dir(vf.Path))}
	}
	return plan,nil
}

// --- resume hide ---
func (s *Service) HideResume(userID,itemID int64) error {
	_,err:=s.db().Exec(`INSERT INTO user_hidden_resume(user_id,item_id,hidden_at) VALUES (?,?,?) ON CONFLICT DO NOTHING`,userID,itemID,time.Now().Unix()); return err
}
func (s *Service) UnhideResume(userID,itemID int64) error {
	_,err:=s.db().Exec(`DELETE FROM user_hidden_resume WHERE user_id=? AND item_id=?`,userID,itemID); return err
}
func (s *Service) HiddenResumeItems(userID int64) ([]ItemSummary,error){
	rows,err:=s.db().Query(`SELECT item_id FROM user_hidden_resume WHERE user_id=? ORDER BY hidden_at DESC`,userID)
	if err!=nil{return nil,err}; defer rows.Close(); var ids []int64
	for rows.Next(){var id int64; if err:=rows.Scan(&id);err==nil{ids=append(ids,id)}}
	out:=[]ItemSummary{}
	for _,id:=range ids{ if d,err:=s.GetItem(id,userID);err==nil{out=append(out,ItemSummary{Item:d.Item,UserData:d.UserData})} }
	return out,nil
}

// --- person edit ---
type EditPersonInfo struct{
	Name string `json:"name"`; Overview string `json:"overview"`; Birthday string `json:"birthday"`
	Deathday string `json:"deathday"`; PlaceOfBirth string `json:"place_of_birth"`
	ProviderIDs map[string]string `json:"provider_ids"`
}
func (s *Service) UpdatePerson(id int64,e EditPersonInfo) error {
	if strings.TrimSpace(e.Name)==""{return fmt.Errorf("name required")}
	if err:=ValidateProviderIDs(e.ProviderIDs);err!=nil{return err}
	ids:=map[string]string{}; for k,v:=range e.ProviderIDs{k=strings.ToLower(k);v=strings.TrimSpace(v);if v!=""{ids[k]=v}}
	_,err:=s.db().Exec(`UPDATE people SET name=?,overview=?,birthday=?,deathday=?,place_of_birth=?,tmdb_id=?,imdb_id=?,provider_ids=? WHERE id=?`,
		e.Name,e.Overview,e.Birthday,e.Deathday,e.PlaceOfBirth,ids["tmdb"],ids["imdb"],providerIDsJSON(ids),id)
	return err
}
func (s *Service) SetPersonImage(id int64,path string) error {
	_,err:=s.db().Exec(`UPDATE people SET image_path=? WHERE id=?`,path,id); return err
}
var _ = sort.Strings
