// The page's service worker is Roomette's, which serves the guest's TCP
// ports at port/N/ of this directory. It is a file of the page's own
// directory so that its scope covers the page.
importScripts("roomette/sw.js");
