package library

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBatch9EditLocksDeleteResume(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	dir := filepath.Join(root, "Film (2020)")
	writeFile(t, filepath.Join(dir, "film.mkv"), "video")
	lib, err := svc.CreateLibrary("Movies", "movie", "normal", []string{root})
	if err != nil { t.Fatal(err) }
	if _, err := svc.ScanLibrary(lib.ID); err != nil { t.Fatal(err) }
	items, _, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if len(items) != 1 { t.Fatalf("items=%d", len(items)) }
	id := items[0].ID
	// edit + auto-lock + provider validation
	if _,_,err := svc.UpdateItemMetadata(id,1,EditItem{Name:"X",ProviderIDs:map[string]string{"imdb":"bad"}}); err==nil { t.Fatal("bad imdb accepted") }
	locks, readonly, err := svc.UpdateItemMetadata(id,1,EditItem{Name:"Edited",Overview:"mine",Year:2021,Genres:[]string{"Drama"},
		People:[]EditPerson{{Name:"Actor A",Role:"Actor",Character:"Hero"}},
		ProviderIDs:map[string]string{"tmdb":"123","imdb":"tt1234567"}})
	if err!=nil||readonly { t.Fatalf("edit %v readonly=%v",err,readonly) }
	if !locks.IsLocked("name")||!locks.IsLocked("overview") { t.Fatalf("auto locks=%v",locks.List()) }
	if _,err:=os.Stat(filepath.Join(dir,"movie.nfo"));err!=nil{t.Fatal("NFO not written")}
	// scrape must not overwrite locked, unlocked updates after unlock
	svc.ApplyScrape(id, ScrapeData{Name:"Scraped",Overview:"theirs",Rating:8.5})
	d,_:=svc.GetItem(id,0)
	if d.Name!="Edited"||d.Overview!="mine"||d.Rating!=8.5 { t.Fatalf("locked scrape %+v",d.Item) }
	svc.SetItemLock(id,"name",false,1)
	svc.ApplyScrape(id, ScrapeData{Name:"Scraped2"})
	d,_=svc.GetItem(id,0); if d.Name!="Scraped2"{t.Fatalf("unlock scrape name=%s",d.Name)}
	// external id lookup
	found,_,_:=svc.ListItems(ListQuery{AnyProviderIDs:[]ProviderIDRef{{Provider:"imdb",Value:"tt1234567"}}})
	if len(found)!=1{t.Fatalf("AnyProviderIdEquals found=%d",len(found))}
	// resume hide keeps progress
	pos:=int64(1230000000); played:=false
	svc.SetUserData(7,id,&played,nil,&pos)
	if got,_:=svc.ResumeItems(7,10);len(got)!=1{t.Fatalf("resume=%d",len(got))}
	svc.HideResume(7,id)
	if got,_:=svc.ResumeItems(7,10);len(got)!=0{t.Fatalf("hidden resume=%d",len(got))}
	hidden,_:=svc.HiddenResumeItems(7)
	if len(hidden)!=1||hidden[0].UserData.PositionTicks!=pos{t.Fatalf("hidden progress %+v",hidden)}
	svc.UnhideResume(7,id)
	if got,_:=svc.ResumeItems(7,10);len(got)!=1||got[0].UserData.PositionTicks!=pos{t.Fatal("restore resume failed")}
	// delete preview matches deep execute, whitelist=root
	plan,err:=svc.DeletePlanFor(id,DeleteDeep,nil)
	if err!=nil||len(plan.Files)!=1||plan.WatchRecords!=1{t.Fatalf("plan %+v %v",plan,err)}
	if _,err:=svc.ExecuteDeletePlan(id,DeleteDeep,nil);err!=nil{t.Fatal(err)}
	if _,err:=os.Stat(filepath.Join(dir,"film.mkv"));!os.IsNotExist(err){t.Fatal("deep file kept")}
	if _,err:=svc.GetItem(id,0);err==nil{t.Fatal("item kept")}
}
func TestBatch9ReadonlyNoNFODeepRefused(t *testing.T){
	svc:=newTestService(t); root:=t.TempDir(); dir:=filepath.Join(root,"Film (2020)")
	writeFile(t,filepath.Join(dir,"film.mkv"),"video")
	lib,_:=svc.CreateLibrary("RO","movie","readonly",[]string{root})
	svc.ScanLibrary(lib.ID)
	items,_,_:=svc.ListItems(ListQuery{LibraryID:lib.ID}); id:=items[0].ID
	_,readonly,err:=svc.UpdateItemMetadata(id,1,EditItem{Name:"RO Edited"})
	if err!=nil||!readonly{t.Fatalf("readonly edit %v %v",readonly,err)}
	if _,err:=os.Stat(filepath.Join(dir,"movie.nfo"));!os.IsNotExist(err){t.Fatal("readonly wrote NFO")}
	if _,err:=svc.ExecuteDeletePlan(id,DeleteDeep,nil);err==nil{t.Fatal("readonly deep allowed")}
}
