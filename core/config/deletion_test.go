package config

import "testing"

func TestExplicitRemovalRequiresCurrentOwner(t *testing.T) {
	var (
		c       = NewConfigurator().(*defaultConfigurator)
		item    = &Configuration{Name: "app", FullPath: "one/app.json", Format: "json", Content: []byte(`{"active":true}`)}
		removed = &Configuration{Name: "app", FullPath: item.FullPath, Deleted: true}
		other   = &Configuration{Name: "app", FullPath: "two/app.yaml", Deleted: true}
	)
	defer c.Close()
	c.apply("nacos", []*Configuration{item})
	c.apply("file", []*Configuration{removed})
	c.apply("nacos", []*Configuration{other, {Name: "app", FullPath: item.FullPath}})
	if !c.Has("app.active") {
		t.Fatal("unrelated deletion or empty value removed current config")
	}
	if names := c.apply("nacos", []*Configuration{removed}); len(names) != 1 || names[0] != "app" || c.Has("app") {
		t.Fatal("deletion not applied", names)
	}
	if names := c.apply("nacos", []*Configuration{removed}); len(names) != 0 {
		t.Fatal("duplicate deletion")
	}
}
