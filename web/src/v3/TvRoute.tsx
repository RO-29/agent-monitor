// /tv keeps the classic look while removing app.css on unmount so legacy selectors do not leak into v3.
import { useLayoutEffect } from "react";
import tvCss from "../styles/app.css?inline";
import TVPage from "../pages/tv/TVPage";

export default function TvRoute() {
  useLayoutEffect(() => {
    const el = document.createElement("style");
    el.dataset.amTvCss = "1";
    el.textContent = tvCss;
    document.head.appendChild(el);
    return () => el.remove();
  }, []);
  return <TVPage />;
}
