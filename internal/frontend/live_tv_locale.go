package frontend

import "golang.org/x/text/language"

// In playbackErrorLocaleMatcher order.
var liveTVNetworkDeniedText = [...]string{
	"Live TV playback was blocked by the source plugin’s network policy. Review the plugin’s network permissions or install an updated version.",
	"Die Netzwerkrichtlinie des Quell-Plugins hat die Live-TV-Wiedergabe blockiert. Prüfe die Netzwerkberechtigungen des Plugins oder installiere eine neuere Version.",
	"La política de red del complemento de origen bloqueó la reproducción de TV en directo. Revisa sus permisos de red o instala una versión actualizada.",
	"La politique réseau du module source a bloqué la lecture de la TV en direct. Vérifiez ses autorisations réseau ou installez une version à jour.",
	"La politica di rete del plugin sorgente ha bloccato la riproduzione della TV in diretta. Controlla le autorizzazioni di rete o installa una versione aggiornata.",
	"配信元プラグインのネットワークポリシーにより、ライブTVの再生がブロックされました。プラグインのネットワーク権限を確認するか、最新版をインストールしてください。",
	"소스 플러그인의 네트워크 정책에 따라 라이브 TV 재생이 차단되었습니다. 플러그인의 네트워크 권한을 확인하거나 업데이트된 버전을 설치하세요.",
	"Het netwerkbeleid van de bronplug-in heeft live-tv geblokkeerd. Controleer de netwerktoegang van de plug-in of installeer een bijgewerkte versie.",
	"Nettverkspolicyen til kildeprogramtillegget blokkerte avspilling av direktesendt TV. Sjekk nettverkstillatelsene eller installer en nyere versjon.",
	"Zasady sieciowe wtyczki źródłowej zablokowały odtwarzanie telewizji na żywo. Sprawdź uprawnienia sieciowe wtyczki lub zainstaluj nowszą wersję.",
	"A política de rede do plugin de origem bloqueou a reprodução da TV ao vivo. Revise as permissões de rede do plugin ou instale uma versão atualizada.",
	"Сетевая политика плагина источника заблокировала воспроизведение прямого эфира. Проверьте сетевые разрешения плагина или установите обновлённую версию.",
	"Källinsticksprogrammets nätverkspolicy blockerade uppspelningen av direktsänd tv. Kontrollera nätverksbehörigheterna eller installera en uppdaterad version.",
	"Kaynak eklentisinin ağ politikası canlı TV oynatımını engelledi. Eklentinin ağ izinlerini gözden geçirin veya güncel bir sürüm yükleyin.",
	"Мережева політика плагіна джерела заблокувала відтворення прямого ефіру. Перевірте мережеві дозволи плагіна або встановіть оновлену версію.",
	"来源插件的网络策略阻止了直播电视播放。请检查插件的网络权限，或安装更新版本。",
	"來源外掛程式的網路原則封鎖了直播電視播放。請檢查外掛程式的網路權限，或安裝更新版本。",
	"Kildepluginnets netværkspolitik blokerede afspilning af live-tv. Kontrollér netværkstilladelserne, eller installér en opdateret version.",
	"Lähdelaajennuksen verkkokäytäntö esti suoran TV-lähetyksen toiston. Tarkista laajennuksen verkkokäyttöoikeudet tai asenna uudempi versio.",
	"Síťová politika zdrojového pluginu zablokovala přehrávání živé televize. Zkontrolujte síťová oprávnění pluginu nebo nainstalujte novější verzi.",
}

func LiveTVNetworkDeniedMessage(host string, languages ...string) string {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	if host != "" {
		return host + " — " + liveTVNetworkDeniedText[locale]
	}
	return liveTVNetworkDeniedText[locale]
}
