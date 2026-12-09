import "@fontsource-variable/inter";
import "@fontsource-variable/jetbrains-mono";
import "./styles/app.css";
import { render } from "@solidjs/web";
import { Router } from "./shell/router.tsx";

const root = document.getElementById("root");
if (root !== null) render(() => <Router>{(props) => props.children}</Router>, root);
