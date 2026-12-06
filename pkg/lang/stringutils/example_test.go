package stringutils_test

import (
	"fmt"

	"github.com/apus-run/gala/pkg/lang/stringutils"
)

func ExampleSlug() {
	fmt.Println(stringutils.Kebab("HTTPServerID"))
	fmt.Println(stringutils.Slug("HTTPServerID"))
	fmt.Println(stringutils.Slug("Café / 春季菜单"))
	// Output:
	// http-server-id
	// httpserverid
	// café-春季菜单
}

func ExampleTruncate() {
	const title = "春季菜单"
	fmt.Println(stringutils.LimitRunes(title, 2, "…"))
	fmt.Println(stringutils.Truncate(title, 5))
	fmt.Println(stringutils.LimitRunes("春季", 2, "…"))
	// Output:
	// 春季…
	// 春
	// 春季
}

func ExampleGetBetween() {
	fmt.Println(stringutils.GetBetween("item[blue][large]", "[", "]"))
	fmt.Printf("missing end: %q\n", stringutils.GetBetween("item[blue", "[", "]"))
	fmt.Println(stringutils.GetAfterLast("menu", "/"))
	// Output:
	// blue
	// missing end: ""
	// menu
}

func ExampleConsumePrefix() {
	tag := "release/v3"
	ok := stringutils.ConsumePrefix(&tag, "release/")
	fmt.Println(ok, tag)
	ok = stringutils.ConsumePrefix(&tag, "release/")
	fmt.Println(ok, tag)
	// Output:
	// true v3
	// false v3
}
