package textutil

import "golang.org/x/net/html"

// HTMLAttr returns the value of n's attribute key, or "".
func HTMLAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}
