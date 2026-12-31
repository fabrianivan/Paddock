// `vite build --emptyOutDir` clears internal/webapp/dist; put back the file that keeps the folder in git.
import { writeFileSync } from "node:fs";
writeFileSync(new URL("../../internal/webapp/dist/README.txt", import.meta.url), "The built web app goes here (npm --prefix web run build:go). This file keeps the folder in git.\n");
