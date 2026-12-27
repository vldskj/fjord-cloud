// A file of the console that is gone, as while a new version is put in place, would leave a blank page.
addEventListener(
  "error",
  function (event) {
    if (!event.target || !/^(SCRIPT|LINK)$/.test(event.target.tagName) || document.getElementById("not-loaded")) return;
    var english = false;
    try {
      english = localStorage.getItem("fjord-language") === "en";
    } catch (e) {}
    var box = document.createElement("div");
    box.id = "not-loaded";
    box.setAttribute("role", "alert");
    box.style.cssText = "padding:32px;font:14px/1.5 system-ui,sans-serif";
    box.textContent = english
      ? "The screen could not be loaded. A new version may have been deployed "
      : "화면을 불러오지 못했습니다. 새 버전이 배포되었을 수 있습니다 ";
    var again = document.createElement("button");
    again.textContent = english ? "Reload" : "새로 고침";
    again.onclick = function () {
      location.reload();
    };
    box.append(again);
    var show = function () {
      document.body.prepend(box);
    };
    if (document.body) show();
    else addEventListener("DOMContentLoaded", show);
  },
  true,
);
