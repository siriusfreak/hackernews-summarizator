package source

import (
	"context"
	"time"

	"hackernews-summarizator/internal/domain"
)

type NewsSource interface {
	Name() string
	TopStories(ctx context.Context, n int) ([]domain.Story, error)
}

// Report sections, by what a story is about, in the order the report lists
// them. The reporter's classifier puts each story into one; a source's own
// section (Info.Section) is where its stories go when the classifier cannot
// answer. A report shows only the sections that have stories.
const (
	SectionAI        = "ai"
	SectionAITools   = "ai-tools"
	SectionResearch  = "research"
	SectionScience   = "science"
	SectionDev       = "dev"
	SectionInfra     = "infra"
	SectionHardware  = "hardware"
	SectionDIY       = "diy"
	SectionSecurity  = "security"
	SectionFreedom   = "freedom"
	SectionReleases  = "releases"
	SectionLongreads = "longreads"
	SectionGames     = "games"
	SectionWorld     = "world"
)

// Sections is every section in report order.
var Sections = []string{SectionAI, SectionAITools, SectionResearch, SectionScience, SectionDev, SectionInfra,
	SectionHardware, SectionDIY, SectionSecurity, SectionFreedom, SectionReleases, SectionLongreads, SectionGames, SectionWorld}

// SectionTitles are the report's section headings.
var SectionTitles = map[string]string{
	SectionAI:        "🤖 AI: модели и компании",
	SectionAITools:   "🧰 AI-агенты и инструменты",
	SectionResearch:  "📄 Исследования",
	SectionScience:   "🔬 Наука",
	SectionDev:       "🛠 Разработка",
	SectionInfra:     "🖥 Инфраструктура",
	SectionHardware:  "⚙️ Железо",
	SectionDIY:       "🔧 DIY",
	SectionSecurity:  "🛡 Безопасность",
	SectionFreedom:   "🕵️ Приватность и цензура",
	SectionReleases:  "📦 Релизы",
	SectionLongreads: "📖 Лонгриды",
	SectionGames:     "🎮 Игры и ретро",
	SectionWorld:     "🌍 Индустрия и общество",
}

// SectionMeaning tells the classifier what belongs where.
var SectionMeaning = map[string]string{
	SectionAI:        "AI как таковой: новые модели и их возможности, бенчмарки, AI-компании и их бизнес, политика и безопасность моделей, влияние AI на работу и общество",
	SectionAITools:   "практические AI-инструменты: агенты, кодинг-ассистенты (Claude Code, Codex, Cursor), MCP, skills и плагины, фреймворки и обвязка для LLM, локальный запуск моделей",
	SectionResearch:  "научная статья или препринт сам по себе (arXiv, конференции), в том числе про модели и ML",
	SectionScience:   "наука вне ИТ: математика (доказательства, Lean), физика, космос, биология, медицина, климат — новости и объяснения",
	SectionDev:       "программирование: языки, компиляторы, библиотеки, инструменты разработчика, практики и архитектура ПО, базы данных глазами разработчика, open source проекты для разработчиков",
	SectionInfra:     "эксплуатация и системы: Linux и другие ОС, сети, DNS, Kubernetes, облака, self-hosting, базы данных в эксплуатации, аварии и разборы инцидентов",
	SectionHardware:  "железо: процессоры, GPU, память, архитектура чипов, производители железа, устройства и электроника как продукты",
	SectionDIY:       "сделай сам: самодельные устройства, электроника своими руками, homelab, умный дом, 3D-печать, ремонт, хаки железа, реверс устройств ради своих нужд",
	SectionSecurity:  "безопасность: уязвимости, CVE, эксплойты, взломы, малварь, аудит, supply chain",
	SectionFreedom:   "приватность и свобода: слежка, сбор данных, цензура и блокировки, обход блокировок, VPN, законы о контроле интернета",
	SectionReleases:  "анонс новой версии конкретной программы или системы (релиз, changelog)",
	SectionLongreads: "большие тексты, которые читают ради самого текста: эссе, размышления, личный опыт, история технологий и людей, обстоятельные расследования",
	SectionGames:     "игры и ретро: разработка игр, игровые движки, эмуляторы, демосцена, ретрокомпьютеры и старые системы",
	SectionWorld:     "индустрия и общество: бизнес, стартапы, рынки, сделки, законы и регулирование (кроме цензуры), образование, работа и карьера, всё остальное",
}

// Info describes a source to the report and the scheduler.
type Info struct {
	Name  string // NewsSource.Name, the stored source_name
	Label string // shown on discussion links and blog items ("HN", "Lobsters", "Simon Willison")
	// Section is where the report lists its stories.
	Section string
	// Ref is a typical score+2*comments of a story worth reading there: a
	// story's heat in the ranking is its own over Ref, so 300 points on HN
	// and 40 on Lobsters weigh alike. 0 = no votes (a feed): heat 1.
	Ref int
	// Interval is the least time between two polls (0 = every run).
	Interval time.Duration
}

// Described is a NewsSource that describes itself; one that does not is a
// discussion source named after itself, polled every run.
type Described interface {
	Info() Info
}

// InfoOf describes s.
func InfoOf(s NewsSource) Info {
	if d, ok := s.(Described); ok {
		i := d.Info()
		if i.Name == "" {
			i.Name = s.Name()
		}
		if i.Label == "" {
			i.Label = i.Name
		}
		if i.Section == "" {
			i.Section = SectionWorld
		}
		return i
	}
	return Info{Name: s.Name(), Label: s.Name(), Section: SectionWorld}
}
