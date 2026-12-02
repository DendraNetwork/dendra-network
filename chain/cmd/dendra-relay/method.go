package main

import (
	"fmt"
	"html"
	"net/http"
	"strconv"
)

// The page repeats byte for byte the one the Python relay answers with, whose doctype keyword is in capitals.
const doctypeWord = "DOCTYPE"

func unsupportedMethod(w http.ResponseWriter, r *http.Request) {
	body := fmt.Sprintf("<!"+doctypeWord+" HTML>\n<html lang=\"en\">\n    <head>\n        <meta charset=\"utf-8\">\n        <title>Error response</title>\n    </head>\n    <body>\n        <h1>Error response</h1>\n        <p>Error code: 501</p>\n        <p>Message: Unsupported method ('%s').</p>\n        <p>Error code explanation: 501 - Server does not support this operation.</p>\n    </body>\n</html>\n", html.EscapeString(r.Method))
	w.Header().Set("Content-Type", "text/html;charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusNotImplemented)
	fmt.Fprint(w, body)
}
